// Unified memory surface — the "one simple system" collapse of the eight
// sibling memory tools (store_fact / forget_fact / search_facts / memory /
// knowledge_search / fetch_knowledge_doc / recall_history / expand_history)
// into THREE verbs the model reasons about without picking a layer:
//
//	remember(content, pin?)  — save. pin=true  → always-in-prompt (Explicit)
//	                                  pin=false → recall-on-demand (Reference)
//	recall(query | id)       — read. spans Explicit + Reference + Knowledge +
//	                                  History, merged and provenance-tagged;
//	                                  id=<recall id> fetches the full item.
//	forget(id)               — drop one item by the id recall handed back.
//
// The four storage layers are UNCHANGED — this file is an interface, not a
// migration. Each verb routes to the same primitives the legacy tools call
// (storeFactNote / memorySave / searchAgentKnowledge / SearchRecall / ...), so
// dedup, supersession, the relevance floor, and scope gating all still apply.
// The distinction the memory-vs-knowledge rule cares about survives as an
// ATTRIBUTE (pin, and the [tag] on every recall hit), not as a tool the model
// has to choose between.
//
// This is THE memory surface. It shipped behind tune_unified_memory so the two
// could be A/B'd, the legacy eight won nothing, and a knob nobody should turn
// is a branch every reader has to hold in their head — so the flag and the
// second surface are gone. The graph tools (link_entities / recall_about /
// forget_graph) were never part of the collapse and are untouched: a
// relationship between named entities is a different question from a passage
// about a topic.

package orchestrate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	corenotes "github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/provenance"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/textutil"
)

// --- mode-aware tool-name phrases -----------------------------------------
//
// Prose in the seed prompts and a few shared handler messages names the memory
// tools literally ("call store_fact", "via knowledge_search"). Under the
// collapsed surface those names don't exist, so these helpers resolve to the
// phrase for the active mode. Seed prompts regenerate on every loadAgent and
// handler messages build per call, so both track the live tune_unified_memory
// flag with no restart. Backticks in the returned strings are fine — the
// no-backticks-in-raw-strings rule only applies to the raw-string prompts these
// splice INTO, not to these double-quoted returns.

func memPinPhrase() string { // save a short, always-in-prompt note
	return "remember (pin=true)"
}

func memFindingSavePhrase() string { // save a pull-only finding
	return "remember (pin=false)"
}

func memRecallPhrase() string { // search your own saved findings
	return "recall"
}

func memKnowledgePhrase() string { // search the curated knowledge corpus
	return "recall"
}

func memHistoryPhrase() string { // search folded-away conversation history
	return "recall"
}

func memForgetPhrase() string { // drop a stored always-in-prompt note by index
	return "forget"
}

func memLessonsLogPhrase() string { // the trio backing the per-user lessons log
	return "remember (pin=true) / forget / recall"
}

func memRefMemToolsClause() string { // how the Reference-Memory layer is reached
	return "the `remember` and `recall` tools"
}

// --- mode-aware prompt rewrite --------------------------------------------
//
// The mem*Phrase helpers above cover prompts that were built with a hole for the
// tool name. Older seed prompts and guidance blocks instead HARDCODE the legacy
// names in prose ("call knowledge_search first", "capture gotchas via
// store_fact") — often several times in one raw-string prompt, where inline
// splicing would shatter the string. rewriteMemoryToolNames is the catch-all: a
// single pass over an assembled system prompt that swaps every legacy memory
// tool token for its collapsed-surface equivalent, but ONLY when the unified
// surface is live (in legacy mode it's a no-op, so the prose ships byte-for-byte
// as tuned). Applied at the two prompt-assembly tails (prependAgentContext,
// appendAgentCapabilityBlocks) so it reaches every surface — web, dispatch,
// worker, synthesis — from one place.
//
// The token set is deliberately underscore-bearing and word-bounded, which makes
// the pass collision-free: `\bknowledge_search\b` cannot match inside
// `skill_knowledge_search` (the underscore is a word char, so there's no
// boundary before "knowledge"), so the distinct skill_* tools are never touched.
// The replacements contain no legacy token, so a second pass is a no-op — the
// two call sites can both run on the same string without double-rewriting.
var legacyMemToolRE = regexp.MustCompile(`\b(knowledge_search|fetch_knowledge_doc|search_facts|recall_history|expand_history|list_facts|memory_search|store_fact|memory_save|forget_fact|memory_forget)\b`)

// unifiedMemToolReplacements maps each legacy tool token to its collapsed-surface
// phrasing. store_fact keeps the pin=true qualifier because the Explicit layer is
// the pinned one — a bare "remember" defaults to the unpinned Reference layer, so
// dropping the qualifier would silently change where the note lands.
var unifiedMemToolReplacements = map[string]string{
	"knowledge_search":    "recall",
	"fetch_knowledge_doc": "recall",
	"search_facts":        "recall",
	"recall_history":      "recall",
	"expand_history":      "recall",
	"list_facts":          "recall",
	"memory_search":       "recall",
	"store_fact":          "remember (pin=true)",
	"memory_save":         "remember",
	"forget_fact":         "forget",
	"memory_forget":       "forget",
}

// rewriteMemoryToolNames swaps hardcoded legacy memory-tool names in an
// assembled prompt for their unified-surface equivalents when the collapsed
// surface is live. No-op under the legacy surface.
func rewriteMemoryToolNames(s string) string {
	return legacyMemToolRE.ReplaceAllStringFunc(s, func(m string) string {
		if r, ok := unifiedMemToolReplacements[m]; ok {
			return r
		}
		return m
	})
}

// unifiedRecallPerLayer caps how many hits recall pulls from each of the four
// layers before merging. Small on purpose — recall fans out across all layers,
// so a generous per-layer k would blow the round's context budget. The caller
// can raise it via k= up to KnowledgeMaxK.
const unifiedRecallPerLayer = 4

// The evidence tool: the exact lines a finding rests on, kept word for word.
// A note is the agent's own words for what it found; evidence is the lines
// themselves, pointed at in a workspace file or quoted from a tool result,
// checked here against where they came from. Core moves the lines into the
// call once the round is in (keepEvidence), so from then on they are kept as
// a note is, and a reply that quotes something outside everything the agent
// kept or read is flagged to the person (docs/design/log-triage.md, part 3).
const (
	evidenceTool        = "evidence"
	evidenceEntryPrefix = "[evidence] " // the same words as core's evidenceEntryPrefix, which finds evidence in a carried block
	evidenceMaxLines    = 40
	evidenceMaxChars    = 4000
	evidenceMinQuote    = 8
)

func (t *chatTurn) evidenceToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name: evidenceTool,
			Description: "Keep the exact lines a finding rests on, so they stay in view word for word for the rest of the conversation while older results are trimmed. " +
				"Point at a workspace file and its line numbers with path and lines (workspace patterns, grep and read_lines give line numbers), or copy a passage from a tool result into quote. " +
				"Either way the lines are checked against where they came from. Use note for what you concluded and evidence for what it rests on; quote from evidence when you answer.",
			Parameters: map[string]ToolParam{
				"path":  {Type: "string", Description: "Workspace-relative path of the file the lines are in."},
				"lines": {Type: "string", Description: fmt.Sprintf("The line or range in that file, as 140001 or 140001-140004 (at most %d lines).", evidenceMaxLines)},
				"quote": {Type: "string", Description: "Instead of path and lines: the passage, copied exactly from a tool result in this conversation."},
				"why":   {Type: "string", Description: "In a few words, what the lines show."},
			},
			Required: []string{"why"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			why := strings.TrimSpace(stringArg(args, "why"))
			if why == "" {
				return "", errors.New("say in why what the lines show")
			}
			path, quote := strings.TrimSpace(stringArg(args, "path")), strings.TrimSpace(stringArg(args, "quote"))
			switch {
			case path != "":
				return t.evidenceFromFile(path, stringArg(args, "lines"), why)
			case quote != "":
				return t.evidenceFromQuote(quote, why)
			}
			return "", errors.New("point at the lines with path and lines, or copy them from a tool result into quote")
		},
	}
}

// evidenceFromFile reads lines from a file in the turn's workspace.
func (t *chatTurn) evidenceFromFile(path, lines, why string) (string, error) {
	from, to, err := evidenceRange(lines)
	if err != nil {
		return "", err
	}
	dir, _ := t.turnWorkspace()
	if dir == "" {
		return "", errors.New("there is no workspace in this conversation to read the file from: copy the passage into quote instead")
	}
	abs, err := ResolveWorkspacePath(dir, path)
	if err != nil {
		return "", err
	}
	f, err := safefile.OpenIn(dir, abs)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var b strings.Builder
	n := 0
	for sc.Scan() {
		n++
		if n < from {
			continue
		}
		if n > to {
			break
		}
		line := sc.Text()
		if r := []rune(line); len(r) > 500 {
			line = string(r[:500]) + "..."
		}
		fmt.Fprintf(&b, "\n%d: %s", n, line)
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if n < from {
		return "", fmt.Errorf("%s has %d lines, so there is no line %d", path, n, from)
	}
	if to > n {
		to = n
	}
	where := fmt.Sprintf("%s line %d", path, from)
	if to > from {
		where = fmt.Sprintf("%s lines %d-%d", path, from, to)
	}
	return evidenceEntry(where, why, b.String()), nil
}

// evidenceRange reads "140001" or "140001-140004", commas allowed.
func evidenceRange(lines string) (from, to int, err error) {
	s := strings.ReplaceAll(strings.TrimSpace(lines), ",", "")
	if s == "" {
		return 0, 0, errors.New("say which lines, as 140001 or 140001-140004")
	}
	a, b, isRange := strings.Cut(s, "-")
	if from, err = strconv.Atoi(strings.TrimSpace(a)); err != nil || from < 1 {
		return 0, 0, fmt.Errorf("%q is not a line number", a)
	}
	to = from
	if isRange {
		if to, err = strconv.Atoi(strings.TrimSpace(b)); err != nil || to < from {
			return 0, 0, fmt.Errorf("%q is not a range of lines", lines)
		}
	}
	if to-from+1 > evidenceMaxLines {
		return 0, 0, fmt.Errorf("that is %d lines; evidence is the few that matter, at most %d: keep the ones the finding rests on", to-from+1, evidenceMaxLines)
	}
	return from, to, nil
}

// evidenceFromQuote checks a quoted passage against what the agent's tools
// returned in this conversation, and names the tool it came from.
func (t *chatTurn) evidenceFromQuote(quote, why string) (string, error) {
	if len(quote) < evidenceMinQuote {
		return "", errors.New("quote the passage itself, not a word or two")
	}
	if len(quote) > evidenceMaxChars {
		return "", fmt.Errorf("that quote is %d characters; evidence is the few lines that matter, at most %d", len(quote), evidenceMaxChars)
	}
	want := strings.Join(strings.Fields(quote), " ")
	from := ""
	t.toolMu.Lock()
	calls := append([]toolCallRecord(nil), t.toolCalls...)
	t.toolMu.Unlock()
	for i := len(calls) - 1; i >= 0 && from == ""; i-- {
		c := calls[i]
		if c.Err == "" && c.Name != evidenceTool && c.Name != noteTool && strings.Contains(strings.Join(strings.Fields(c.Result), " "), want) {
			from = c.Name
		}
	}
	if from == "" && t.session != nil {
		for i := len(t.session.Messages) - 1; i >= 0 && from == ""; i-- {
			for _, c := range t.session.Messages[i].ToolCalls {
				if c.Err == "" && c.Name != evidenceTool && c.Name != noteTool && strings.Contains(strings.Join(strings.Fields(c.Result), " "), want) {
					from = c.Name
					break
				}
			}
		}
	}
	if from == "" {
		return "", errors.New("that passage is not in any tool result in this conversation, word for word: copy it exactly, or point at the file with path and lines")
	}
	return evidenceEntry("from a "+from+" result", why, "\n"+strings.TrimSpace(quote)), nil
}

// evidenceEntry is one piece of evidence as it is kept: where it came from,
// why it matters, then the lines.
func evidenceEntry(where, why, lines string) string {
	return evidenceEntryPrefix + where + " (why: " + strings.Join(strings.Fields(why), " ") + ")" + lines
}

// noteToolDef is the agent's scratchpad for the conversation: a finding
// written down in a sentence or two right after reading the result it came
// from. A long run reads results far larger than what it needs from them, and
// compaction trims each one a few rounds later; without notes the agent went
// back to recall the same results over and over. A note is a tool call in the
// conversation itself, so it costs the prompt cache nothing, compaction never
// trims it (core noteToolName), and a fold carries it word for word, within a
// turn and across turns (withCarriedNotes). It lasts as long as the
// conversation does: anything to keep beyond it is remember.
func (t *chatTurn) noteToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name: noteTool,
			Description: "Write down a finding you will need later in this conversation, in a sentence or two, right after reading the result it came from: a count, a name, an error, a time, a conclusion, and where it came from. " +
				"Notes stay in view for the rest of the conversation, while older tool results are trimmed to fit the context, so a note means not having to go back for the result. " +
				"Before recalling or re-running an earlier result, check your notes. For something to keep beyond this conversation, use remember instead.",
			Parameters: map[string]ToolParam{
				"text": {Type: "string", Description: fmt.Sprintf("The finding, in a sentence or two (at most %d characters).", noteAskChars)},
			},
			Required: []string{"text"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			text, _ := args["text"].(string)
			text = strings.TrimSpace(text)
			if text == "" {
				return "", errors.New("say what you found in text")
			}
			if n := len([]rune(text)); n > noteMaxChars {
				return "", fmt.Errorf("a note is a sentence or two, at most %d characters, and this one is %d: keep the finding, not the result", noteAskChars, n)
			}
			if n := t.notesMade.Add(1); n > notesPerTurnMax {
				return "", fmt.Errorf("this turn already has %d notes, the most it may make: fold several findings into fewer notes", notesPerTurnMax)
			}
			return "Noted.", nil
		},
	}
}

// unifiedMemoryTools returns the three collapsed verbs, gated to the layers this
// agent actually has. When every layer is suppressed the trio is omitted (the
// caller checks the same condition), so the model never sees dead tools.
func (t *chatTurn) unifiedMemoryTools() []AgentToolDef {
	return []AgentToolDef{t.rememberToolDef(), t.recallToolDef(), t.forgetToolDef()}
}

// hasAnyMemoryLayer reports whether at least one memory layer is available this
// turn — the gate for surfacing the unified trio at all.
func (t *chatTurn) hasAnyMemoryLayer() bool {
	return t.agentHasRetrievableContent() || !t.inferredOff() || !t.explicitOff()
}

// --- remember -------------------------------------------------------------

func (t *chatTurn) rememberToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "remember",
			Description: "Save something worth keeping. ONE decision: `pin`.\n\n**pin=true**, a SHORT note that must shape EVERY future turn (a preference, an identity fact). It's injected into your prompt automatically from now on, so keep it to a sentence and use it sparingly. Examples: \"User prefers metric units.\", \"Deploy header is X-Auth: <jwt>.\"\n\nAn order on how you work (never or always do X) goes to propose_rule, not a pinned note.\n\n**pin=false** (default), a longer FINDING you might need to look up later (an API spec, a config recipe, a working approach, a document detail). It's stored for retrieval, not injected; you get it back later via `recall`. Paragraph-length, self-contained.\n\nRule of thumb: if you'd want it in front of you unprompted → pin=true; if you'd go looking for it when a relevant question comes up → pin=false. The framework dedupes either way. Don't re-save something `recall` just returned.\n\nNever pin a record of something you did (a picture you made, a message you sent). A note true only for a while (a status, today's plan) takes `expires`.\n\nRequired: `content`. Optional: `pin`, `topic` (snake_case bucket for findings), `subject` (short heading for a finding).",
			Parameters: map[string]ToolParam{
				"content": {Type: "string", Description: "What to remember, as a self-contained statement. For pin=true keep it to one sentence; for a finding, several sentences to a paragraph with enough context to make sense later out of context."},
				"pin":     {Type: "boolean", Description: "true → always-in-prompt note (durable preference/identity/instruction). false (default) → recall-on-demand finding (reference material)."},
				// pin=true writes through storeFactNote, the same path store_fact
				// uses, so it takes the same declaration. Offering it on one and
				// not the other would classify the identical note differently
				// depending on which tool the model happened to reach for.
				"domain":  {Type: "string", Enum: []string{"self", "world"}, Description: "(pin=true) Whether the person telling you this SETTLES it. \"self\" = about them: a preference, their name, their goals, they are the authority. \"world\" = true or false independently of who said it: a server, a version, how some system behaves, being told is not having checked, and recall marks these so a remark is not later quoted as established fact."},
				"expires": {Type: "string", Description: "(pin=true) When the note stops being true, for one that holds only a while: " + corenotes.ExpiryHelp + ". Leave it out for a note that stays true."},
				"origin":  {Type: "string", Enum: []string{"told", "concluded"}, Description: "(pin=true) Where the note came from. \"told\" = someone said it to you. \"concluded\" = you worked it out yourself, from tool results or your own reasoning. Recall labels the two differently, so a conclusion is never later passed off as something the user said. Left out, it is saved as concluded."},
				"topic":   {Type: "string", Description: "(findings only) snake_case bucket slug, e.g. `acme_api`. Reuse one from the \"Known topics\" block when it fits, or mint a new one. Omit for `general`."},
				"subject": {Type: "string", Description: "(findings only) short heading for THIS finding, e.g. \"Acme API rotates tokens every 24h\". Optional."},
			},
			Required: []string{"content"},
			Caps:     []Capability{CapWrite},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			content := strings.TrimSpace(stringArg(args, "content"))
			if content == "" {
				return "", errors.New("content is required")
			}
			// "Closes Monday" read a week on means the wrong Monday.
			dated, err := t.datedText(content)
			if err != nil {
				return "", err
			}
			content = dated
			args["content"] = dated
			if boolArg(args, "pin") {
				if t.explicitOff() {
					return "", errors.New("always-in-prompt memory is disabled for this agent: call remember with pin=false (or omit pin) to save a recall-only finding instead")
				}
				expires, err := noteExpiry(stringArg(args, "expires"), t.user, time.Now())
				if err != nil {
					return "", err
				}
				return t.storeFactNote(ctx, content, claimDomainArg(args), claimOriginArg(args), expires)
			}
			if t.inferredOff() {
				// Deliberately does NOT steer to pin=true: reference material
				// funneled into the always-in-prompt block bloats every future
				// turn. Pinning is only for what independently qualifies.
				return "", errors.New("recall memory is disabled for this agent: the finding was NOT saved. Do not re-save it with pin=true unless it is genuinely a short durable preference or instruction that belongs in every prompt; reference material should simply not be saved here")
			}
			// memorySave reads content/topic/subject straight off args.
			return t.memorySave(ctx, args)
		},
	}
}

// --- recall ---------------------------------------------------------------

// recallMissingQuery is the refusal of a recall with neither a query nor an
// id. Seen live as a first-round batch beside a recall that worked, the other
// calls carrying 18 to 25 bytes of arguments: most likely a layer or a topic
// alone, asked for as if it listed that source. The log names the arguments
// that came (never their values), so the next one says what was sent.
func recallMissingQuery(args map[string]any) error {
	names := make([]string, 0, len(args))
	for k := range args {
		names = append(names, k)
	}
	sort.Strings(names)
	Debug("[recall] refused: no query or id (arguments: %s)", strings.Join(names, ", "))
	if strings.TrimSpace(stringArg(args, "layer")) != "" || strings.TrimSpace(stringArg(args, "topic")) != "" {
		return errors.New("recall needs `query` (what to look for) or an `id` to read. `layer` and `topic` only narrow a search: call again with `query` and keep them.")
	}
	return errors.New("query or id is required")
}

func (t *chatTurn) recallToolDef() AgentToolDef {
	// A corpus-only agent (recallCorpusOnly) gets a tool that IS corpus search —
	// no multi-layer framing, no `layer` knob — so what the model is told matches
	// what recall can actually return. Every other agent gets the full four-layer
	// verb plus an optional `layer` filter to narrow to one source on demand.
	desc := "Look something up across ALL of your memory at once: no need to pick a source. Pass `query` to search; each hit is tagged with where it came from:\n\n  [pinned]    your always-in-prompt notes\n  [finding]   things you saved with remember (may have drifted, verify when it matters)\n  [knowledge] authoritative uploaded/shared docs (source of truth)\n  [history]   earlier in this conversation, aged out of view\n\nEvery hit carries an `id:`. A placeholder in your context that says \"read it back with recall id=res:...\" stands for text taken out of view to make room: pass that id to read it, a page at a time. To read the FULL item behind a hit (a whole document, the surrounding conversation), call recall again with that `id`. Pass the same id to `forget` to delete it (findings and pinned notes only). Ids come ONLY from a recall result in front of you: never construct, guess, or reuse an id-shaped string from anywhere else. With no id in hand, search with `query` first.\n\nTo restrict the search to a SINGLE source, pass `layer` (e.g. `knowledge` to answer strictly from authoritative docs). Omit it to search everything. Pass `topic` to narrow [finding]/[knowledge] hits to one topic bucket.\n\nA 'no matches' result means your memory genuinely has nothing on this: do NOT speculate from it. Required: `query` OR `id`. Optional: `k`, `layer`, `topic`."
	layerEnum := []string{"knowledge", "finding", "pinned", "history"}
	if t.recallSessionsOpen() {
		// Earlier sessions with this person, found by their markers
		// (session_markers.go).
		desc = strings.Replace(desc, "aged out of view\n", "aged out of view\n  [session]   an earlier session with this person: read it with its id, and give the person its link when you answer from it\n", 1)
		layerEnum = append(layerEnum, "session")
	}
	params := map[string]ToolParam{
		"query": {Type: "string", Description: "What to look for, in natural language. Your current question, trimmed to the gist, usually works."},
		"id":    {Type: "string", Description: "An id COPIED from a recall hit you can see (e.g. `doc:...`, `span:...`, `mem:...`, `fact:...`), or from a placeholder in your context that says to read it back with recall (`res:...`). Returns the full item behind that id instead of searching. Never assemble one yourself: with no id in front of you, pass `query` instead."},
		"k":     {Type: "number", Description: "Max hits in TOTAL, split across the layers searched (default 4 per layer; per-layer share capped by the knowledge ceiling). Leave default unless you want a wider or narrower net."},
		"layer": {Type: "string", Enum: layerEnum, Description: "Optional. Restrict the search to ONE source, named by the tag you see on hits: `knowledge` (authoritative docs), `finding` (your saved findings), `pinned` (always-in-prompt notes), or `history` (earlier conversation). Omit to search all four. Use `knowledge` when the answer must come strictly from the corpus."},
		"topic": {Type: "string", Description: "Optional snake_case topic slug: narrows [finding] and [knowledge] hits to one subject bucket (pinned notes and history aren't topic-filed). Pass a slug from the \"Known topics\" block, e.g. the one you filed a finding under with remember. Omit to span all topics."},
	}
	if t.recallCorpusOnly() {
		desc = "Look something up in your knowledge corpus: the authoritative uploaded/shared documents this agent answers from. Pass `query` to search; each hit carries a `doc:` id, and calling recall again with that id returns the full document. Ids come ONLY from a recall result in front of you (never construct or guess one; with no id in hand, search with `query` first.\n\nA 'no matches' result means the corpus genuinely has nothing on this), do NOT speculate from it or fall back to general knowledge. Required: `query` OR `id`. Optional: `k`, `topic`."
		params = map[string]ToolParam{
			"query": {Type: "string", Description: "What to look for, in natural language. Your current question, trimmed to the gist, usually works."},
			"id":    {Type: "string", Description: "A `doc:...` id COPIED from a recall hit you can see. Returns the full document behind it instead of searching. Never assemble one yourself: with no recall result in hand, pass `query` instead."},
			"k":     {Type: "number", Description: "Max hits (default 4, cap follows the knowledge ceiling). Leave default unless you want a wider net."},
			"topic": {Type: "string", Description: "Optional snake_case topic slug to scope the search to one subject bucket (from the \"Known topics\" block). Omit to search across all topics (broadest)."},
		}
	}
	return AgentToolDef{
		Tool: Tool{
			Name:        "recall",
			Description: desc,
			Parameters:  params,
			// Read-only content-wise, but the combined verb also fronts
			// forget-adjacent ids; CapRead keeps it in every read pool.
			Caps: []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if id := strings.TrimSpace(stringArg(args, "id")); id != "" {
				return t.recallFetch(id)
			}
			query := strings.TrimSpace(stringArg(args, "query"))
			if query == "" {
				return "", recallMissingQuery(args)
			}
			out, leads, err := t.recallSearch(query, args)
			t.noteIssuedRecallIDs(out)
			t.takeRecalledLeads(leads)
			return out, err
		},
	}
}

// recallCorpusOnly reports whether this agent's recall must be capped to the
// authoritative Knowledge layer. True when the agent keeps NO memory of its own
// — both Explicit and Inferred are off — which is the "answer strictly from
// authoritative sources" configuration (KB readers, compliance bots). For such
// an agent, folding conversation [history] in beside the corpus dilutes the
// grounding, and the guarantee must not hinge on the model remembering to pass
// layer=knowledge, so it's enforced here rather than left to the prompt.
func (t *chatTurn) recallCorpusOnly() bool {
	return t.explicitOff() && t.inferredOff()
}

// recallLayerSet resolves which layers a recall call searches: the caller's
// optional `layer` arg (default = all four) capped by recallCorpusOnly, then
// PRUNED to the layers this agent can actually serve this turn. Pruning
// happens here — before the budget split — because k is a TOTAL divided
// across the layers searched: counting a gated layer silently shrank every
// live layer's share (k=8 over 4 requested but 2 live layers handed each
// live layer 2 hits instead of 4). An unrecognized value falls back to all
// rather than silently narrowing to a wrong single layer. Keys match the
// [tag] prefixes recall stamps on hits. An empty result means the caller
// named a layer this agent has disabled.
func (t *chatTurn) recallLayerSet(args map[string]any) map[string]bool {
	if t.recallCorpusOnly() {
		return map[string]bool{"knowledge": true}
	}
	var layers map[string]bool
	switch strings.ToLower(strings.TrimSpace(stringArg(args, "layer"))) {
	case "knowledge":
		layers = map[string]bool{"knowledge": true}
	case "finding", "findings":
		layers = map[string]bool{"finding": true}
	case "pinned":
		layers = map[string]bool{"pinned": true}
	case "history":
		layers = map[string]bool{"history": true}
	case "session", "sessions":
		layers = map[string]bool{"session": true}
	default: // "", "all", or unrecognized → search everything
		layers = map[string]bool{"pinned": true, "finding": true, "knowledge": true, "history": true, "session": true}
	}
	if !t.recallSessionsOpen() {
		delete(layers, "session")
	}
	// The owner's pinned notes reach someone else on a channel only when the
	// owner shares them, as in the prompt (memory_scope.go).
	if t.explicitOff() || !t.ownLayerShared(defaultShareNotes) {
		delete(layers, "pinned")
	}
	if t.inferredOff() {
		delete(layers, "finding")
	}
	return layers
}

// recallPerLayerBudget resolves the caller's k into a per-layer depth. k is
// the TOTAL hit budget, split across the layers being searched (ceiling
// division, so k=5 over 4 layers still returns something per layer) —
// matching the legacy per-tool k=total semantics instead of silently
// multiplying the ask by the layer count. No k keeps the tuned per-layer
// default; the per-layer share is capped by the knowledge ceiling.
func recallPerLayerBudget(args map[string]any, layerCount int) int {
	v, ok := args["k"].(float64)
	if !ok || v <= 0 {
		return unifiedRecallPerLayer
	}
	if layerCount < 1 {
		layerCount = 1
	}
	perLayer := (int(v) + layerCount - 1) / layerCount
	if maxK := KnowledgeMaxK(); perLayer > maxK {
		perLayer = maxK
	}
	if perLayer < 1 {
		perLayer = 1
	}
	return perLayer
}

// recallSearch fans out across every available layer, applies the shared
// relevance floor, and renders one merged, provenance-tagged block. One embed
// covers Reference + Knowledge (ChunkScopeAll, split by provenance); facts and
// history run their own indexes. leads is the text of each note shown that was
// saved while reading outside content and names a destination or reads as an
// instruction (OutsideLeadMarker), for the caller to take on as taint.
func (t *chatTurn) recallSearch(query string, args map[string]any) (out string, leads []string, err error) {
	layers := t.recallLayerSet(args)
	if len(layers) == 0 {
		// The caller named a layer this agent has disabled (e.g. layer=pinned
		// with Explicit memory off). Say so instead of reporting a hollow
		// "no matches" the model would read as a genuine miss.
		return "", nil, errors.New("that memory layer is disabled for this agent: omit `layer` to search the layers that are available")
	}
	perLayer := recallPerLayerBudget(args, len(layers))
	now := time.Now()
	// ONE query embed serves every layer below (facts, chunks, history) —
	// each previously embedded independently: three serial round-trips to the
	// single embed GPU per recall. Best-effort: on failure each layer falls
	// back to its own non-vector path (keyword/substring), same as before.
	var qVec []float32
	if GetEmbeddingConfig().Enabled {
		ectx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if v, err := Embed(ectx, query); err == nil {
			qVec = v
		}
		cancel()
	}
	var sections []string
	// pinnedNotes collects the [pinned] notes served this call so the
	// [finding] layer can drop a verbatim duplicate (same content saved as
	// both a fact and a finding injected twice).
	var pinnedNotes []string

	// [pinned] — Explicit Memory. Tagged with fact:<id> so forget can target
	// the exact note regardless of its position in the prompt block. An aging or
	// stale note carries an as-of hint so the model weights it accordingly.
	// Same affordances as legacy search_facts: a fact naming a known graph
	// entity gets the recall_about nudge, and a query that matches only
	// RETIRED notes surfaces the tombstone explanation ("you had X; dropped on
	// <date>") instead of a silent miss the model would paper over with a
	// stale prior.
	if layers["pinned"] {
		facts := SearchMemoryFactsVec(t.memStore(), t.factsNS(), query, qVec)
		if t.cleanRoom() {
			facts = ownSavedFacts(facts)
		}
		if len(facts) > perLayer {
			facts = facts[:perLayer]
		}
		if len(facts) > 0 {
			ents := ListGraphEntities(t.memStore(), t.factsNS())
			var b strings.Builder
			pinScores := recallScoreLog{query: query, layer: "pinned (shown only; the fact search drops the rest)"}
			for _, f := range facts {
				score := float32(-1)
				if len(qVec) > 0 && len(f.Vector) == len(qVec) {
					score = Cosine(qVec, f.Vector)
				}
				pinScores.add(SearchHit{Score: score, ReportID: "fact:" + f.ID, Title: f.Note}, "shown")
				pinnedNotes = append(pinnedNotes, f.Note)
				mark := OutsideLeadMarker(f.Exposed, f.Note)
				if mark != "" {
					leads = append(leads, f.Note)
				}
				fmt.Fprintf(&b, "- [pinned] %s%s%s%s\n  id: fact:%s\n",
					strings.TrimSpace(f.Note), mark, factEntityNudge(ents, f.Note), FactStalenessNote(f, now), f.ID)
			}
			pinScores.emit()
			sections = append(sections, strings.TrimRight(b.String(), "\n"))
		} else if hole := explainRetiredHole(t.memStore(), t.factsNS(), query); hole != "" && !t.cleanRoom() {
			sections = append(sections, "[pinned] "+hole)
		}
	}

	// [finding] + [knowledge] — one vector search over both, split by
	// provenance. Skip the query entirely when neither layer is wanted. When
	// only ONE of the two is live (layer= narrowing, or Inferred memory off),
	// scope the search to that provenance so the other side's chunks don't
	// occupy candidate slots that then get discarded — a layer=finding recall
	// was otherwise starved by curated hits outranking findings in the pool,
	// exactly the depth legacy memory_search (ChunkScopeDerivedOnly) had.
	if layers["finding"] || layers["knowledge"] {
		scope := recallChunkScope(layers)
		// Optional topic narrowing, same semantics as legacy knowledge_search /
		// memory_search: scopes the agent's own corpus to one bucket (uploads
		// stay in scope). Facts and history aren't topic-partitioned, so the
		// other layers ignore it. remember files findings by topic — without
		// this, the model could file by topic but never narrow by it.
		topic := normalizeTopic(stringArg(args, "topic"))
		ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
		defer cancel()
		hits := t.searchOwnKnowledge(ctx, topic, query, qVec, perLayer*2, t.skillsActive, scope)
		var findings, knowledge []SearchHit
		scores := recallScoreLog{query: query, layer: "knowledge/finding"}
		for _, h := range hits {
			if h.Score < RelevanceFloor {
				scores.add(h, "below floor")
				continue
			}
			if chunkProvenance(h.Source, h.ReportID) == "derived" {
				if !layers["finding"] {
					scores.add(h, "finding layer off")
					continue // Reference layer not searched this turn
				}
				// Cross-layer dedup: content saved as BOTH a pinned fact and a
				// finding otherwise injects twice in one recall. The pinned
				// copy wins (it carries the fact id + staleness affordances).
				if findingMatchesPinned(h.Text, pinnedNotes) {
					scores.add(h, "same as a pinned note")
					continue
				}
				scores.add(h, "finding")
				findings = append(findings, h) // collect all; recency re-rank + cap below
			} else if layers["knowledge"] && len(knowledge) < perLayer {
				scores.add(h, "shown")
				knowledge = append(knowledge, h)
			} else {
				scores.add(h, "past the per-layer cap")
			}
		}
		scores.emit()
		// Findings (self-saved reference material) get recency-reordered so a
		// fresher finding outranks an equally-relevant older one; curated
		// [knowledge] is authoritative source-of-truth and is left as ranked.
		findings = rerankFindingsByRecency(findings, now)
		if len(findings) > perLayer {
			findings = findings[:perLayer]
		}
		leads = append(leads, findingLeads(findings)...)
		if s := renderRecallChunks("finding", "mem", findings); s != "" {
			sections = append(sections, s)
		}
		if s := renderRecallChunks("knowledge", "doc", knowledge); s != "" {
			sections = append(sections, s)
		}
	}

	// [history] — folded-away conversation spans. Best-effort: agents with no
	// archive simply contribute nothing. Capped out for corpus-only agents so
	// past conversation never poses as an authoritative source. Floored like
	// the other layers — an unfloored layer injected tangential old
	// conversation on any weak match.
	if layers["history"] {
		var hh []SearchHit
		for _, source := range t.historySources() {
			hh = append(hh, SearchRecallVec(t.memStore(), source, query, qVec, perLayer)...)
		}
		sort.SliceStable(hh, func(i, j int) bool { return hh[i].Score > hh[j].Score })
		if len(hh) > perLayer {
			hh = hh[:perLayer]
		}
		var b strings.Builder
		scores := recallScoreLog{query: query, layer: "history"}
		defer scores.emit()
		for _, h := range hh {
			if h.Score < RelevanceFloor {
				scores.add(h, "below floor")
				continue
			}
			scores.add(h, "shown")
			label := h.Title
			if label == "" {
				label = h.Section
			}
			id := "span:" + h.ReportID
			if strings.HasPrefix(h.ReportID, "res:") {
				id = h.ReportID // text compaction kept, read back by its own id
			}
			fmt.Fprintf(&b, "- [history] %s\n  id: %s\n  %s\n", label, id, recallSnippet(h.Text))
		}
		if s := strings.TrimRight(b.String(), "\n"); s != "" {
			sections = append(sections, s)
		}
	}

	// [session] — earlier sessions with this person, by their markers
	// (session_markers.go). The id reads the conversation itself.
	if layers["session"] {
		if s := t.recallSessionHits(query, qVec, perLayer); s != "" {
			sections = append(sections, s)
		}
	}

	if len(sections) == 0 {
		return recallNoMatchMessage(layers), leads, nil
	}
	return strings.Join(sections, "\n\n"), leads, nil
}

// findingLeads is the excerpt of each finding shown that OutsideLeadMarker
// marks, as recall shows it.
func findingLeads(hits []SearchHit) []string {
	var out []string
	for _, h := range hits {
		if OutsideLeadMarker(h.Exposed, h.Text) != "" {
			out = append(out, knowledgeSearchExcerpt(h.Text))
		}
	}
	return out
}

// recalledLeadFence labels the fence around a recalled finding saved while
// reading outside content that names a destination or reads as an instruction.
const recalledLeadFence = "finding saved while reading outside content"

// takeRecalledLeads taints this turn with each note recall just showed that
// was saved while reading outside content and names a destination or reads as
// an instruction. What a page planted can come back days later as the agent's
// own note: a send to an address only that note named went unjudged, because
// nothing in the turn that recalled it had read anything outside. Now the
// turn's next outbound action is judged against the note, as against the page
// it came from. Not when the owner suspended tightening; logged either way.
func (t *chatTurn) takeRecalledLeads(leads []string) {
	if t == nil || len(leads) == 0 {
		return
	}
	tainted := taintChecksActions(t.agent)
	for _, l := range leads {
		if tainted {
			t.taintTurn(ToolScanVerdict{Status: ScanFlagged, Span: textutil.Clip(strings.Join(strings.Fields(l), " "), 400)})
		}
	}
	t.turnDiag("recall-outside-lead", fmt.Sprintf(
		"recall showed %d note(s) saved while reading outside content that name somewhere to send something or read as an instruction; actions that send anything out are checked against them for the rest of this turn", len(leads)))
	Log("[orchestrate.instruction-shape] agent=%s recalled outside leads=%d tainted=%v", t.agent.ID, len(leads), tainted)
}

// recallChunkScope maps the live layer set onto the vector search's provenance
// scope: when only one of [finding]/[knowledge] is being searched, scope to
// that provenance so the other side's chunks don't occupy candidate slots that
// then get discarded. Only meaningful when at least one of the two is set.
func recallChunkScope(layers map[string]bool) ChunkScope {
	switch {
	case !layers["knowledge"]:
		return ChunkScopeDerivedOnly
	case !layers["finding"]:
		return ChunkScopeCuratedOnly
	}
	return ChunkScopeAll
}

// findingMatchesPinned reports whether a finding's chunk text is a verbatim
// (whitespace/case-insensitive) duplicate of one of the pinned notes already
// rendered in this recall — the read-time cross-layer dedup. Equality only:
// a finding that merely OVERLAPS a fact usually carries extra context worth
// showing.
func findingMatchesPinned(text string, pinnedNotes []string) bool {
	if len(pinnedNotes) == 0 {
		return false
	}
	want := normalizeFindingText(text)
	if want == "" {
		return false
	}
	for _, n := range pinnedNotes {
		if normalizeFindingText(n) == want {
			return true
		}
	}
	return false
}

// recallNoMatchMessage tailors the empty-result text to the layers that were
// actually searched, so a scoped recall doesn't claim it swept everything —
// including when a layer was pruned by the agent's memory gates rather than
// the caller's `layer` arg. The invariant across every variant: absence is
// not evidence — never infer an answer from a miss.
func recallNoMatchMessage(layers map[string]bool) string {
	if len(layers) == 1 && layers["knowledge"] {
		return "No matches in your knowledge corpus. Don't infer an answer from the absence or fall back to general knowledge: say the corpus had nothing on it."
	}
	if len(layers) == 1 {
		var only string
		for k := range layers {
			only = k
		}
		return fmt.Sprintf("No matches in your %s memory. Don't infer an answer from the absence: either widen the search (omit `layer`) or say you found nothing.", only)
	}
	// Name exactly what was searched: with a gated layer pruned, claiming a
	// sweep of "pinned notes" the agent doesn't have would be a false negative
	// the model can't distinguish from a real one.
	labels := []struct{ key, label string }{
		{"pinned", "pinned notes"},
		{"finding", "findings"},
		{"knowledge", "knowledge"},
		{"history", "conversation history"},
		{"session", "earlier sessions"},
	}
	var searched []string
	for _, l := range labels {
		if layers[l.key] {
			searched = append(searched, l.label)
		}
	}
	return fmt.Sprintf("No matches anywhere in your memory (%s). Don't infer an answer from the absence: either rephrase, or proceed and say your memory had nothing on it.", strings.Join(searched, ", "))
}

// rerankFindingsByRecency re-orders finding hits by semantic score × recency, so
// a fresher finding outranks an equally-relevant older one. Findings are
// self-saved reference material, so they age off their ingestion Date at the
// "slow" half-life (VolSlow). No-op when recency weighting is off (strength 0)
// or there's nothing to reorder — so the default-safe case pays nothing.
func rerankFindingsByRecency(findings []SearchHit, now time.Time) []SearchHit {
	strength := RecencyWeight()
	if strength <= 0 || len(findings) < 2 {
		return findings
	}
	type scored struct {
		h SearchHit
		s float64
	}
	ranked := make([]scored, len(findings))
	for i, h := range findings {
		prov := MemoryProvenance{Volatility: VolSlow}
		if h.Date != "" {
			if ts, err := time.Parse(time.RFC3339, h.Date); err == nil {
				prov.AsOf = ts
			}
		}
		ranked[i] = scored{h, float64(h.Score) * prov.RecencyMultiplier(now, strength)}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].s > ranked[j].s })
	out := make([]SearchHit, len(ranked))
	for i, r := range ranked {
		out[i] = r.h
	}
	return out
}

// recallAgeNote renders a finding's saved date as a short freshness hint, or ""
// when there's no parseable date. Absolute date (not "N days ago") so the model
// judges it against today rather than a relative phrase that drifts.
func recallAgeNote(date string) string {
	saved := savedOn(date)
	if saved == "" {
		return ""
	}
	ts, _ := time.Parse(time.RFC3339, date)
	stamp := "(saved " + saved
	// A bare date is inert: it makes the model do the arithmetic AND draw the
	// conclusion. Findings are mostly notes about EXTERNAL systems — an API's
	// request shape, an endpoint path, a library's quirk — which change without
	// telling us, and acting on a stale one costs a wrong tool and a debugging
	// detour that never questions the memory. So say what the age MEANS, the
	// way the fact store already does on pull ("re-verify before relying").
	//
	// Graded rather than binary because most findings are fine: nothing under
	// a season gets a warning, so the caution keeps its force where it lands.
	switch days := int(time.Since(ts).Hours()) / 24; {
	case days >= 365:
		stamp += fmt.Sprintf(", ~%dmo ago: OLD; if this describes an external system (an API shape, an endpoint, a version), re-verify before relying on it", days/30)
	case days >= 90:
		stamp += fmt.Sprintf(", ~%dd ago: may have changed since", days)
	}
	return stamp + ")"
}

// savedOn is the day a stored passage was saved, "2006-01-02", or "" when its
// date is missing or unreadable (never a made-up one).
func savedOn(date string) string {
	if strings.TrimSpace(date) == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339, date)
	if err != nil {
		return ""
	}
	return ts.Format("2006-01-02")
}

// knowledgeAgeNote is a curated passage's saved date, plain: "(saved
// 2006-01-02)". Not the graded caution a finding gets, since a reference
// document is not wrong for being old; but without the date a pre-event
// research note read as current, and an agent answered from one about a
// company that had since gone public.
func knowledgeAgeNote(date string) string {
	if saved := savedOn(date); saved != "" {
		return "(saved " + saved + ")"
	}
	return ""
}

// renderRecallChunks formats a bucket of vector hits under a [tag], stamping an
// id of the form <prefix>:<ReportID> so recall/forget can round-trip it. Uses
// an excerpt (not the full chunk) to keep recall from dumping whole documents.
// Findings carry a graded age hint so the model can weight their freshness;
// curated knowledge carries its saved date alone (knowledgeAgeNote).
func renderRecallChunks(tag, idPrefix string, hits []SearchHit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	for _, h := range hits {
		name := strings.TrimSpace(h.Title)
		if name == "" {
			name = strings.TrimSpace(strings.TrimPrefix(h.Section, "## "))
		}
		if name == "" {
			name = "(untitled)"
		}
		excerpt := knowledgeSearchExcerpt(h.Text)
		mark := ""
		if tag == "finding" {
			mark = OutsideLeadMarker(h.Exposed, h.Text)
		}
		if mark != "" {
			// Fenced as the page it came from was (takeRecalledLeads).
			excerpt = textutil.UntrustedFence(recalledLeadFence, excerpt)
		}
		fmt.Fprintf(&b, "- [%s] %s%s\n  id: %s:%s\n  %s\n", tag, name, mark, idPrefix, h.ReportID,
			strings.ReplaceAll(excerpt, "\n", "\n  "))
		age := knowledgeAgeNote(h.Date)
		if tag == "finding" {
			age = recallAgeNote(h.Date)
		}
		if age != "" {
			fmt.Fprintf(&b, "  %s\n", age)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// recallSnippet trims a history passage for the search view.
func recallSnippet(text string) string {
	s := strings.TrimSpace(text)
	s = textutil.Clip(s, 300)
	return strings.ReplaceAll(s, "\n", "\n  ")
}

// recallIDWasIssued reports whether this id has ever been handed to the agent
// in this conversation — in a tool result, or typed by the user.
//
// It answers the question the old error could not: is this a MALFORMED id, or
// an INVENTED one? Observed live 2026-09-03: an agent three messages into a
// session with no recall behind it called recall(id:"2bd98b45-..."), a UUID it
// had never been given, for "that research" that did not exist. The error told
// it the format — "pass an id exactly as recall returned it (doc:... / mem:... /
// span:... / fact:...)" — so it corrected the FORMAT and re-sent the same invented
// reference twice: first "knowledge:2bd98b45-...", a prefix that was not even in
// the list it had just been shown, then "doc:2bd98b45-...". Two rounds spent
// making a fabrication better-formed, because the message only ever talked
// about shape.
//
// Drives the WORDING only, never access. A scan can miss a legitimately issued
// id — compaction elides old tool-result bodies, and an id can arrive from
// somewhere this does not look — so a false negative must cost a slightly wrong
// message, never a refused lookup.
func (t *chatTurn) recallIDWasIssued(id string) bool {
	if t == nil || strings.TrimSpace(id) == "" {
		return false
	}
	t.forgetOfferedMu.Lock()
	offered := t.forgetOffered[strings.TrimSpace(id)]
	t.forgetOfferedMu.Unlock()
	if offered {
		return true
	}
	if t.session == nil {
		return false
	}
	// The bare reference counts: an id is issued as "doc:<ref>", and an agent
	// re-prefixing a real ref it already holds is malformed, not invented. The
	// prefix is stripped whether or not it is a KIND we know, because
	// "wrongkind:abc123" over a real abc123 is a formatting slip, while
	// "knowledge:2bd98b45-..." over a ref nobody ever saw is the fabrication —
	// what separates them is the reference, never the word in front of it.
	ref := id
	if i := strings.IndexByte(id, ':'); i > 0 && i < len(id)-1 {
		ref = id[i+1:]
	}
	for _, m := range t.session.Messages {
		if strings.Contains(m.Content, ref) {
			return true
		}
		for _, tc := range m.ToolCalls {
			if strings.Contains(tc.Result, ref) {
				return true
			}
		}
	}
	return false
}

// inventedRecallIDError is what an id nobody handed out gets back.
//
// Written as a DIRECTIVE, not a format spec, because a format spec is what the
// model was answering when it re-sent the same fabricated reference with a
// better prefix. Same shape as inspect_run's id-less refusal, and for the same
// reason: naming the tool that produces real ids is the only instruction that
// ends the loop.
func (t *chatTurn) inventedRecallIDError(id string) error {
	// A near miss is named, not taken: the id is almost one this turn was
	// given, a copy slip rather than an invention. Observed: an agent dropped
	// four characters from the middle of a fact id and was told no such id
	// had ever been given, with no way back to the real one. forget deletes,
	// so the real id is only NAMED here; the model re-sends it.
	if near := t.nearestIssuedRecallID(id); near != "" {
		return fmt.Errorf("%q is not an id you were given, but it is a few characters off %q, which you were. Ids are opaque: copy one exactly, character for character, from the recall output. If %q is the one you meant, call again with it", id, near, near)
	}
	return fmt.Errorf("no id %q has been given to you in this conversation, so there is nothing to fetch. recall ids are opaque and come ONLY from a recall result you can see: they are never constructed, guessed, or built from a UUID. Call recall with `query` (a natural-language description of what you are after) and use an id from ITS output. If you were about to answer the user, do that instead: nothing here is blocking you", id)
}

// recallFetch returns the FULL item behind a recall id — the drill-down that
// subsumes fetch_knowledge_doc (doc:/mem:) and expand_history (span:).
func (t *chatTurn) recallFetch(id string) (string, error) {
	kind, ref, ok := splitRecallID(id)
	if !ok {
		if !t.recallIDWasIssued(id) {
			return "", t.inventedRecallIDError(id)
		}
		return "", fmt.Errorf("unrecognized id %q, pass an id exactly as recall returned it (doc:... / mem:... / span:... / fact:...)", id)
	}
	// Text compaction took out of view is handed out by the placeholder left
	// in its place, not by a recall result, so its id is checked against what
	// this conversation kept: an id is a hash of the text, so one that finds
	// nothing was never kept here.
	if kind == "res" {
		if out, ok := t.readKept(ref); ok {
			return out, nil
		}
		return "Nothing is kept under that id in this conversation. Copy the id exactly from the placeholder that names it, or search with `query`.", nil
	}
	// A well-formed id for something nobody ever handed out is the same
	// fabrication wearing a correct prefix, and the miss messages below all
	// invite a retry ("re-run the search", "it may have been forgotten") that
	// is exactly wrong for it.
	if !t.recallIDWasIssued(id) {
		return "", t.inventedRecallIDError(id)
	}
	switch kind {
	case "doc", "mem":
		// What the agent learned is the owner's reference layer: a stranger
		// on a channel opens it only when the owner shares it.
		if kind == "mem" && !t.ownLayerShared(defaultShareReference) {
			return "What this agent has learned is not shared with this conversation.", nil
		}
		// Both curated docs and derived findings reconstruct through the
		// same doc-assembly handler — its allow predicate already spans the
		// agent's own derived corpus plus attached/curated collections.
		return t.fetchKnowledgeDocToolDef().Handler(t.ctx, map[string]any{"doc_id": ref})
	case "span":
		var chunks []EmbeddedChunk
		for _, source := range t.historySources() {
			if chunks = FetchRecallSpanChunks(t.memStore(), source, ref); len(chunks) > 0 {
				break
			}
		}
		if len(chunks) == 0 {
			return "No such history span (it may have been cleared).", nil
		}
		doc := AssembleChunkDoc(chunks, 8000)
		if strings.TrimSpace(doc) == "" {
			return "That span is empty.", nil
		}
		return doc, nil
	case "fact":
		if !t.ownLayerShared(defaultShareNotes) {
			return "The owner's pinned notes are not shared with this conversation.", nil
		}
		for _, f := range ListMemoryFacts(t.memStore(), t.factsNS()) {
			if f.ID == ref {
				return f.Note, nil
			}
		}
		return fmt.Sprintf("No pinned note with id fact:%s, it may have been forgotten.", ref), nil
	case "sess":
		if !t.recallSessionsOpen() {
			return "Earlier sessions are not available to you in this one.", nil
		}
		return t.readSessionForRecall(ref), nil
	default:
		return "", fmt.Errorf("unrecognized id kind %q", kind)
	}
}

// --- forget ---------------------------------------------------------------

func (t *chatTurn) forgetToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "forget",
			Description: fmt.Sprintf("Delete something from your memory. Deleting is by id only; search first if you do not have one.\n\n  id, from a recall hit:\n    fact:<id>  a pinned note (or pass a bare number matching the index in your %q prompt block, then ALWAYS also pass quote)\n    mem:<id>   a finding you saved with remember\n  query, no id in hand: DELETES NOTHING. It lists the closest pinned notes and findings with their ids; then delete the ones that are exactly what was asked for, one forget(id=...) call each. A similar-sounding match is not a match: if none is right, delete nothing and say so.\n\n[knowledge] and [history] items are NOT deletable here: knowledge is admin-managed source-of-truth, and history is the immutable record of what was said. Required: `id` OR `query`.", t.factsBlockName()),
			Parameters: map[string]ToolParam{
				"id":    {Type: "string", Description: fmt.Sprintf("The id from a recall hit (fact:... or mem:...), or a bare 1-based number to drop the matching pinned note in your %q block.", t.factsBlockName())},
				"quote": {Type: "string", Description: "With a bare-number id: a distinctive phrase copied verbatim from the note you're deleting, so the right note is dropped even if the numbered list shifted since you read it. Ignored for fact:/mem: ids (those are stable)."},
				"query": {Type: "string", Description: "Without an id: what you are looking to delete. Lists the closest pinned notes and findings with their ids and deletes nothing."},
				"k":     {Type: "number", Description: "(query mode) how many candidates to list per kind (default 5, hard-capped)."},
			},
			Caps: []Capability{CapWrite},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			// A clean-room session may not DELETE durable memory, for the
			// same reason it may not write it — and more so: a write it
			// should not have made can be removed afterwards, and a note it
			// should not have deleted is gone.
			//
			// remember inherits this from storeFactNote, which refuses on the
			// save path. forget reaches the stores directly, so it had no
			// guard at all: the legacy forget_fact carried one, and with the
			// legacy surface removed there was no guarded path left. Found by
			// pointing an incognito test at the verb that replaced it.
			if t.cleanRoom() {
				return "", t.refuseDurableMemoryInCleanRoom("nothing deleted",
					"a deletion would outlive the conversation that asked for it, and cannot be undone")
			}
			if err := t.strangerMayNotForget(); err != nil {
				return "", err
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				// Query-mode: bulk finding delete, same engine as the legacy
				// memory(action="forget") — search-then-delete with the shared
				// relevance floor and maxForgetK cap, so a loose query can't
				// wipe the store.
				if strings.TrimSpace(stringArg(args, "query")) != "" {
					if t.inferredOff() {
						return "", errors.New("recall memory is disabled for this agent: there are no findings to forget")
					}
					return t.memoryForget(args)
				}
				return "", errors.New("id or query is required")
			}
			// Bare integer → prompt-block index (the affordance the model has
			// for a pinned note it sees in its prompt but never recalled).
			// Quote-verified: the numbered list can shift mid-turn (a remember
			// can trigger supersession or a sweep), and a stale bare index
			// would hard-delete the wrong note.
			if n, err := strconv.Atoi(id); err == nil {
				quote := strings.TrimSpace(stringArg(args, "quote"))
				removed, reason, ok := ForgetMemoryFactByIndexQuoted(t.memStore(), t.factsNS(), n, quote)
				if !ok {
					return "", fmt.Errorf("nothing deleted: %s", reason)
				}
				return fmt.Sprintf("Forgot pinned note: %q.", removed.Note), nil
			}
			kind, ref, ok := splitRecallID(id)
			if !ok {
				if !t.recallIDWasIssued(id) {
					return "", t.inventedRecallIDError(id)
				}
				return "", fmt.Errorf("unrecognized id %q, pass fact:..., mem:..., or a bare number", id)
			}
			// Same fabrication guard recall uses. Deleting by an invented id is
			// harmless (nothing matches), but "it may already be gone" reads as
			// confirmation that the thing existed and is now handled, which is
			// the worst possible answer to a made-up id.
			if !t.recallIDWasIssued(id) {
				return "", t.inventedRecallIDError(id)
			}
			switch kind {
			case "fact":
				// An open item is closed rather than deleted: declining it is
				// an answer, and the owner can still put it back.
				if f, ok := GetMemoryFactByID(t.memStore(), t.factsNS(), ref); ok && !f.Retired() && f.MemKind == provenance.MemKindOpenItem {
					closeOpenItem(t.memStore(), t.agent.ID, f, time.Now())
					return "Closed the open item: it is off your saved notes. The owner can restore it from the Memory panel.", nil
				}
				if ForgetMemoryFactByID(t.memStore(), t.factsNS(), ref) {
					return "Forgot pinned note.", nil
				}
				return fmt.Sprintf("No pinned note with id fact:%s, it may already be gone.", ref), nil
			case "mem":
				return t.forgetFindingByReportID(ref)
			case "doc":
				return "That's [knowledge]: admin-managed source-of-truth. It can't be deleted from here.", nil
			case "span":
				return "That's [history]: the immutable record of the conversation. It can't be deleted from here.", nil
			case "sess":
				return "That's [session]: an earlier conversation, which the person deletes from their session list. It can't be deleted from here.", nil
			default:
				return "", fmt.Errorf("unrecognized id kind %q", kind)
			}
		},
	}
}

// forgetFindingByReportID deletes an entire saved finding (all chunks sharing
// the ReportID) from Reference Memory, scoped to the agent's own derived
// corpus so an id from another context can't reach across. Whole-finding
// granularity matches the "forget this one thing" mental model better than the
// legacy per-chunk delete.
func (t *chatTurn) forgetFindingByReportID(reportID string) (string, error) {
	if VectorDB == nil {
		return "", errors.New("vector store unavailable")
	}
	agentPrefix := knowledgeSource(t.memName(), t.agent.ID, "")
	var ids []string
	var gone []EmbeddedChunk
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return c.ReportID == reportID }) {
		inScope := c.Source == agentPrefix || strings.HasPrefix(c.Source, agentPrefix+":")
		// A pooled finding is in the owner's copy; the pool's rules say
		// whether this runner may remove it (memory_pool.go).
		if !inScope && t.inPool(c) {
			if why := poolRemovalRefusal(t.agent, t.memName(), c); why != "" {
				return why, nil
			}
			inScope = true
		}
		if !inScope || chunkProvenance(c.Source, c.ReportID) != "derived" {
			return fmt.Sprintf("id mem:%s doesn't point at one of your own findings (it may be knowledge, already deleted, or from another context). Only findings you saved with remember can be forgotten.", reportID), nil
		}
		ids = append(ids, c.ID)
		gone = append(gone, c)
	}
	if len(ids) == 0 {
		// Not a finding's ReportID — maybe it's a single chunk's row id (the
		// granularity legacy memory(forget) addressed by mem_id). Same scope +
		// derived-only gates as the ReportID path, so surgical per-chunk
		// deletes work here too instead of dead-ending.
		var c EmbeddedChunk
		if VectorDB.Get(EmbeddedChunks, reportID, &c) {
			inScope := c.Source == agentPrefix || strings.HasPrefix(c.Source, agentPrefix+":")
			if !inScope && t.inPool(c) {
				if why := poolRemovalRefusal(t.agent, t.memName(), c); why != "" {
					return why, nil
				}
				inScope = true
			}
			if inScope && chunkProvenance(c.Source, c.ReportID) == "derived" {
				t.keepPoolRemoval([]EmbeddedChunk{c})
				DeleteChunksByIDs(VectorDB, []string{reportID})
				Log("[orchestrate.unified_memory.forget] user=%q agent=%q dropped chunk id=%s topic=%q",
					t.memName(), t.agent.ID, reportID, c.Section)
				return "Forgot that memory entry.", nil
			}
		}
		return fmt.Sprintf("No finding with id mem:%s, it may already be gone.", reportID), nil
	}
	t.keepPoolRemoval(gone)
	DeleteChunksByIDs(VectorDB, ids)
	Log("[orchestrate.unified_memory.forget] user=%q agent=%q dropped finding report_id=%s (%d chunks)",
		t.memName(), t.agent.ID, reportID, len(ids))
	return "Forgot that finding.", nil
}

// splitRecallID parses a "<kind>:<ref>" recall id. Returns ok=false when the
// string has no recognized prefix.
func splitRecallID(id string) (kind, ref string, ok bool) {
	i := strings.IndexByte(id, ':')
	if i <= 0 || i == len(id)-1 {
		return "", "", false
	}
	kind = id[:i]
	ref = id[i+1:]
	switch kind {
	case "fact", "mem", "doc", "span", "sess", "res":
		return kind, ref, true
	}
	return "", "", false
}

// recallIDLine finds each id recall prints ("  id: fact:...").
var recallIDLine = regexp.MustCompile(`(?m)^\s*id:\s*(\S+)`)

// noteIssuedRecallIDs records the ids a recall result shows, so they count as
// given for the rest of the turn. The thread scan in recallIDWasIssued only
// sees messages saved when a turn ENDS, so an id this same turn's recall had
// just printed was refused as invented when the agent went to use it.
func (t *chatTurn) noteIssuedRecallIDs(out string) {
	if t == nil || out == "" {
		return
	}
	matches := recallIDLine.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return
	}
	t.forgetOfferedMu.Lock()
	defer t.forgetOfferedMu.Unlock()
	if t.forgetOffered == nil {
		t.forgetOffered = map[string]bool{}
	}
	for _, m := range matches {
		t.forgetOffered[strings.TrimSpace(m[1])] = true
	}
}

// nearestIssuedRecallID is the id this turn was given that the refused one
// is closest to, when it is close enough to be a copy slip (a few characters
// dropped, doubled or changed) and of the same kind. "" when nothing is.
func (t *chatTurn) nearestIssuedRecallID(id string) string {
	if t == nil {
		return ""
	}
	id = strings.TrimSpace(id)
	kind := ""
	if i := strings.IndexByte(id, ':'); i > 0 {
		kind = id[:i]
	}
	t.forgetOfferedMu.Lock()
	defer t.forgetOfferedMu.Unlock()
	best, bestDist := "", 0
	for cand := range t.forgetOffered {
		if kind != "" && !strings.HasPrefix(cand, kind+":") {
			continue
		}
		d := editDistance(id, cand)
		// A slip, not a different id: within a fifth of the length, at most 8.
		limit := len(cand) / 5
		if limit > 8 {
			limit = 8
		}
		if d == 0 || d > limit {
			continue
		}
		if best == "" || d < bestDist {
			best, bestDist = cand, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between two short strings.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}

// recallScoreLog writes one debug line per recall layer: every candidate with
// its score and what became of it, and the floors that applied. Without it
// the only way to set the operator floor (Admin, Retrieval, Recall min score)
// was to guess: recall showed what it kept and never how close the rest came,
// and a made-up word pulled unrelated documents through with no number to
// say by how much.
type recallScoreLog struct {
	query, layer string
	entries      []string
}

func (l *recallScoreLog) add(h SearchHit, fate string) {
	label := strings.TrimSpace(h.Title)
	if label == "" {
		label = strings.TrimSpace(h.Section)
	}
	if r := []rune(label); len(r) > 48 {
		label = string(r[:45]) + "..."
	}
	l.entries = append(l.entries, fmt.Sprintf("%.3f %s %q (%s)", h.Score, h.ReportID, label, fate))
}

func (l *recallScoreLog) emit() {
	if len(l.entries) == 0 {
		return
	}
	floors := fmt.Sprintf("floor %.2f", RelevanceFloor)
	if ms := RecallMinScore(); ms > 0 && l.layer != "history" {
		// Applied inside the knowledge search, before these candidates: what
		// fell under it is already gone and not listed here.
		floors += fmt.Sprintf(", operator floor %.2f (applied first)", ms)
	}
	Debug("[recall] %q %s, %s: %s", firstLineSnippet(l.query, 80), l.layer, floors, strings.Join(l.entries, "; "))
}

// historySources are the archives recall's [history] layer reads: this
// conversation's, then the agent's home thread's. The home thread alone was
// searched once, so in any other conversation what had been folded or taken
// out of view was archived and never found.
func (t *chatTurn) historySources() []string {
	home := operatorLCMSource(t.agent.ID, cortexSessionID(t.agent.ID))
	out := []string{}
	if sess := t.threadSessionID(); sess != "" {
		if own := operatorLCMSource(t.agent.ID, sess); own != home {
			out = append(out, own)
		}
	}
	// The agent's home thread is the owner's, the cortex: someone else on a
	// channel searches it only when the owner shares it, as in the prompt.
	// Under Fresh it is another conversation, so this one's alone.
	if !t.ownLayerShared(defaultShareCortex) || t.cleanRoom() {
		return out
	}
	return append(out, home)
}

// recallSessionsOpen reports whether recall reaches this agent's earlier
// sessions this turn. Never for someone other than the owner on a channel:
// those sessions are the owner's conversations with everyone, and no share
// switch hands them out.
func (t *chatTurn) recallSessionsOpen() bool {
	return t.sessionRecallActive() && !t.strangerOnChannel()
}
