// update_notes — the LLM-in-band "Working notes" layer. A single bounded,
// REWRITABLE block of running state, distinct from store_fact (append durable
// rules) and memory_save (semantic pull-only recall). Opt-in per agent via
// AgentRecord.EnableNotes; Builder can seed the initial text via SeedNotes.
//
// Storage reuses the fact layer's per-(user, agent) scope: the same
// "agent:<id>" namespace in the caller's per-user sub-store, a different table
// (core_notes). See core/notesstore.go.

package orchestrate

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notes"
)

// agentOperatingNotes returns the effective Working notes for an agent, gated
// on EnableNotes and falling back to the record's SeedNotes when the store is
// empty. Used by the non-chatTurn prompt-assembly sites (dispatch, scheduled,
// eval). Returns the zero value (renders nothing) when notes are off.
func agentOperatingNotes(db Database, agent AgentRecord) OperatingNotes {
	if !agent.EnableNotes {
		return OperatingNotes{}
	}
	return ResolveOperatingNotes(db, factsNamespace(agent.ID), agent.SeedNotes)
}

// operatingNotes is the chatTurn variant: same as agentOperatingNotes but also
// suppresses notes in an incognito session (no stored state surfaced), matching
// how facts() nils for incognito turns — a claim this comment carried for a
// while before facts() actually did it, which is how the gap went unnoticed.
func (t *chatTurn) operatingNotes() OperatingNotes {
	if !t.agent.EnableNotes {
		return OperatingNotes{}
	}
	if t.cleanRoom() {
		return OperatingNotes{}
	}
	return ResolveOperatingNotes(t.memStore(), factsNamespace(t.agent.ID), t.agent.SeedNotes)
}

// AgentStateNamespace is the store namespace an agent's per-agent state lives
// under — its Explicit Memory facts and its Working-notes block.
//
// Exported for a HOSTING APP that owns an agent's identity per turn. Anvil
// rewrites agent.ID to scope memory per project, so its own review surface has
// to address the same namespace the runtime wrote to. Deriving it a second time
// in the app is how the two come to disagree about where a note lives, and the
// symptom of that is a panel that shows nothing while the model reads something.
func AgentStateNamespace(agentID string) string { return factsNamespace(agentID) }

// --- HTTP handler ---------------------------------------------------------

// notesRoute serves the Working notes block to the Memory modal.
//
//	GET  → the effective text (store, or the record's SeedNotes when the
//	       store is empty), when it was last rewritten, whether notes are
//	       enabled for this agent, and the cap.
//	POST → replaces the block wholesale, same semantics as update_notes.
//
// Notes were the one memory layer with no owner-facing surface: facts, graph
// and Reference Memory all had panels, notes had only the cross-layer text
// search. They are also the layer the model rewrites on its own, unprompted
// and unreviewed, and the one that renders nearest the top of the prompt — so
// a wrong note steered every turn with nowhere to go and look at it. That is
// how a stale "pending task: <tool> with <args>" survived across sessions.
//
// user is the STATE scope; the caller resolves and authorizes it, matching
// factsRoute (RequireUser on the web surfaces, an appliance scope for
// the per-scope variant).
func (T *OrchestrateApp) notesRoute(at memAt) http.HandlerFunc {
	return jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return nil, err
			}
			ns := factsNamespace(m.agentID)
			stored := LoadOperatingNotes(m.udb, ns)
			eff := ResolveOperatingNotes(m.udb, ns, m.agent.SeedNotes)
			return map[string]any{
				"text":    eff.Text,
				"enabled": m.agent.EnableNotes,
				// Whether the READER can turn them on. An app agent's flags come
				// from its code-registered spec and its record is hidden from the
				// pickers, so there is no editor to send anyone to — telling them
				// to go to one is the same unfollowable advice as pointing a macOS
				// operator at a Linux package. The panel hides itself instead.
				"can_enable": !isAppAgent(m.agentID),
				"cap":        OperatingNotesCap,
				// What each register costs, biggest first — the same measurement
				// the over-cap refusal quotes at the agent. Served rather than
				// computed in the panel so the person trimming the block and the
				// model trimming it read one number; a browser-side count would
				// disagree the first time a heading appeared inside a code fence.
				"sections": notes.SectionSizes(eff.Text),
				// Distinguishes "the agent wrote this" from "nobody has written
				// anything, you're looking at the configured seed" — clearing is
				// meaningless in the second case, and the panel says which it is.
				"from_seed":  strings.TrimSpace(stored.Text) == "" && strings.TrimSpace(eff.Text) != "",
				"updated_at": stored.UpdatedAt,
			}, nil
		}),
		"POST": jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
			Text string `json:"text"`
			// Optional, and the same semantics update_notes has: replace one
			// named part, remove it when the text is empty, leave the rest
			// alone. The owner's path and the agent's path go through one
			// implementation because two of them is how they come to disagree
			// about where a note lives.
			Section string `json:"section"`
		}) (any, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return nil, err
			}
			ns := factsNamespace(m.agentID)
			text := strings.TrimSpace(body.Text)
			if section := strings.TrimSpace(body.Section); section != "" {
				next, err := notes.ApplyNoteSection(ResolveOperatingNotes(m.udb, ns, m.agent.SeedNotes).Text, section, text)
				if err != nil {
					return nil, jsonapi.BadRequest(err.Error())
				}
				text = next
			}
			if n := len([]rune(text)); n > OperatingNotesCap {
				msg := fmt.Sprintf("notes are %d characters, over the %d limit", n, OperatingNotesCap)
				if advice := notes.OverCapAdvice(text); advice != "" {
					msg += ". " + advice
				}
				return nil, jsonapi.BadRequest(msg)
			}
			if _, over := SaveOperatingNotes(m.udb, ns, text); over {
				return nil, jsonapi.BadRequest(fmt.Sprintf("over the %d character limit", OperatingNotesCap))
			}
			return jsonapi.Empty(http.StatusNoContent), nil
		}),
	}.Serve
}

// notesCopy names the block a write lands in. The write PATH is identical for
// the agent-wide block and a task's: same cap, same splice, same refusal naming
// the largest sections. The only thing that genuinely differs is where what you
// just wrote will turn up, and that is the one thing the model has to be told,
// so it is the only thing parameterized.
type notesCopy struct {
	name  string // "your Working notes" / "this task's notes"
	lands string // finishes the confirmation sentence after a whole-block write
	// key-value store, where set, is said when a write is refused over the limit and
	// its largest section is a list of items named by id (notes.KVSection):
	// where such a list goes instead, with %q for the section. Set only where
	// that place comes with the notes: a task's runs get the kv_store tool
	// beside update_notes (kv_store.go).
	kvStore string
	// lists, where set, is what that key-value store holds. A write that starts or
	// grows a section named for one of its lists is refused whatever its
	// size (notes.KVCopy): notes keeping a second copy of a list the
	// key-value store keeps, which an instruction written before the key-value store asks for.
	lists func() []notes.KVList
}

// copiesKV refuses a write by the agent that would start or grow a
// section of current named for a list the key-value store holds; nil otherwise. The
// person, writing in the notes panel, is not held to it.
func (c notesCopy) copiesKV(ctx context.Context, ns, current, next string) error {
	if c.lists == nil || notesWrittenByPerson(ctx) {
		return nil
	}
	section, l, ok := notes.KVCopy(current, next, c.lists())
	if !ok {
		return nil
	}
	Log("[notes] %s: %q copies the key-value store list %s; refused", ns, section, l.Name)
	held := fmt.Sprintf("%d entries", l.Count)
	if l.Count == 1 {
		held = "1 entry"
	}
	return fmt.Errorf("NOT saved: the %q section is a copy of the key-value store list %s (%s), which is where those entries are kept: after acting on one, kv_store set it with list=%q; before acting, kv_store check it there. Put any items from the section that are not in that list yet into it with kv_store set, and leave the section out of %s. An instruction to keep them in notes was written before the key-value store: follow it with the key-value store list instead", section, l.Name, held, l.Name, c.name)
}

// writesKV reports whether a section write is itself a list of items by
// id, where c says such a list goes elsewhere.
func (c notesCopy) writesKV(section, text string) bool {
	if c.kvStore == "" || strings.TrimSpace(text) == "" {
		return false
	}
	_, ok := notes.KVSection("## " + section + "\n" + text)
	return ok
}

// kvAdvice is c's word on a refused write's largest section, when it is
// a key-value store; "" otherwise.
func (c notesCopy) kvAdvice(text string) string {
	if c.kvStore == "" {
		return ""
	}
	name, ok := notes.KVSection(text)
	if !ok {
		return ""
	}
	return " " + fmt.Sprintf(c.kvStore, name)
}

var (
	agentNotesCopy = notesCopy{name: "your Working notes", lands: "this block now appears in full at the top of every future turn"}
	taskNotesCopy  = notesCopy{name: "this task's notes", lands: "the next run of this task reads this block",
		kvStore: "%q is a list of items by id: a list like that belongs in the key-value store, one entry per item in a list named for what it holds (set it after acting, check it before), where it is looked up by key instead of read whole every run. Move the items there with kv_store set, drop the section, and keep in notes only the rule for using it."}
)

// notesToolParams is the shared parameter schema. Shared rather than written
// twice because the section semantics (create, replace in place, empty removes)
// are the part a second copy would get subtly wrong, and a model told two
// different rules for one tool name follows whichever it read last.
func notesToolParams(limit int) map[string]ToolParam {
	return map[string]ToolParam{
		"text": {
			Type:        "string",
			Description: fmt.Sprintf("The new content. Without `section`: the complete new block, replacing the current one entirely (this is not an append). With `section`: just that section's body. Max %d characters for the whole block either way. Empty string clears the block, or removes the named section.", limit),
		},
		"section": {
			Type:        "string",
			Description: "Optional. The name of the part to update: a short label you choose (\"in flight\", \"deployment quirks\"). Creates it the first time, replaces it in place afterwards, and leaves every other part of the block untouched. Matching ignores case and spacing, so write the same register the same way and it lands in the same place. \"(untitled)\" is the text above the first heading. Omit to rewrite the whole block. A section that leaves the block over the limit is saved as you wrote it, and the other sections are condensed to make room: the reply says which.",
		},
	}
}

// notesByPersonKey marks a notes write a person made in the notes panel.
type notesByPersonKey struct{}

// notesWrittenByPerson reports whether ctx is a person's write, which is
// never condensed: what they did not touch is not changed under them.
func notesWrittenByPerson(ctx context.Context) bool {
	by, _ := ctx.Value(notesByPersonKey{}).(bool)
	return by
}

// fitNotes condenses doc's sections other than keep to fit within limit
// characters, by the worker model; a var so a test stands in for the model.
var fitNotes = fitNotesByWorker

// fitNotesAround is next, a notes block a section write left over limit,
// with section's body exactly as written and the rest condensed to fit, and
// what it condensed ("\"ENGAGED\" 1978 to 640, ..."). Every other section
// must still be there and the whole must fit; else an error, and the write
// is refused as it was. Tried twice, the second time asking for less.
func fitNotesAround(ctx context.Context, next, section, body string, limit int) (string, string, error) {
	alone, err := notes.ApplyNoteSection("", section, body)
	if err != nil {
		return "", "", err
	}
	if len([]rune(alone)) >= limit*3/4 {
		return "", "", fmt.Errorf("the section alone is %d characters, too much of the %d to fit the rest around", len([]rune(alone)), limit)
	}
	before := map[string]int{}
	for _, s := range notes.SectionSizes(next) {
		before[s.Name] = s.Runes
	}
	var last error
	for _, target := range []int{limit * 85 / 100, limit * 65 / 100} {
		fitted, err := fitNotes(ctx, next, section, target)
		if err != nil {
			last = err
			continue
		}
		// The agent's section as it wrote it, whatever the condensing did
		// to it, in its place.
		fitted, err = notes.ApplyNoteSection(fitted, section, body)
		if err != nil {
			last = err
			continue
		}
		if n := len([]rune(fitted)); n > limit {
			last = fmt.Errorf("condensed to %d characters, still over %d", n, limit)
			continue
		}
		after := map[string]int{}
		for _, s := range notes.SectionSizes(fitted) {
			after[s.Name] = s.Runes
		}
		var missing, said []string
		for _, s := range notes.SectionSizes(next) {
			got, ok := after[s.Name]
			switch {
			case !ok && s.Name != notes.UntitledSection:
				missing = append(missing, s.Name)
			case got < s.Runes && !strings.EqualFold(s.Name, section):
				said = append(said, fmt.Sprintf("%q %d to %d", s.Name, before[s.Name], got))
			}
		}
		if len(missing) > 0 {
			last = fmt.Errorf("condensing dropped %s", strings.Join(missing, ", "))
			continue
		}
		if len(said) == 0 {
			said = append(said, "the other sections")
		}
		return fitted, strings.Join(said, ", "), nil
	}
	return "", "", last
}

// fitNotesByWorker asks the worker model for doc with every section but keep
// condensed, the whole within target characters.
func fitNotesByWorker(ctx context.Context, doc, keep string, target int) (string, error) {
	o, ok := agenthostApp()
	if !ok {
		return "", fmt.Errorf("no model to condense with")
	}
	prompt := fmt.Sprintf("Shorten these working notes to at most %d characters in total. They are an agent's notes on its own work, which it reads at the start of every turn.\n\n"+
		"Rules:\n"+
		"- Keep every line that starts with \"## \" exactly as written, and keep the sections in the same order.\n"+
		"- Leave the section headed \"%s\" exactly as it is.\n"+
		"- Shorten the other sections, and any text above the first heading: keep facts, names, numbers, ids, dates and anything still open; drop repetition, narration and what is plainly finished.\n"+
		"- Add nothing that is not already in the notes.\n"+
		"- Reply with the notes alone: no commentary and no code fence.\n\n"+
		"The notes:\n\n%s", target, keep, doc)
	resp, err := o.WorkerChat(ctx, []Message{{Role: "user", Content: prompt}}, WithCaller("notes.condense"), WithThink(false), WithMaxTokens(2000))
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", fmt.Errorf("the model gave nothing back")
	}
	out := strings.TrimSpace(resp.Content)
	if strings.HasPrefix(out, "```") {
		out = strings.TrimPrefix(out, "```")
		if i := strings.Index(out, "\n"); i >= 0 {
			out = out[i+1:]
		}
		out = strings.TrimSuffix(strings.TrimSpace(out), "```")
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("the model gave nothing back")
	}
	return strings.TrimSpace(out) + "\n", nil
}

// overLimitAdvice is what a refused write says beyond "too long": how far
// over, the least to cut, and a length to aim for that leaves room. Told only
// that it was over, a model trimmed a few characters per try (1,575, then
// 1,532, then 1,514) and ran out of attempts before it fit.
func overLimitAdvice(n, limit int) string {
	over := n - limit
	aim := limit * 85 / 100 / 50 * 50
	return fmt.Sprintf("%d over the %d limit. Cut at least %d characters; aim for about %d, so the next change fits too", over, limit, over, aim)
}

// notesWriteHandler is the write half of update_notes, shared by the agent-wide
// block and the per-task one.
//
// A section write splices into the RESOLVED notes, seed included. Against
// storage alone, an agent configured with a seed whose store is still empty
// would have its first section write silently discard everything it was set up
// with: the seed renders in the prompt but is not stored, so the splice would
// start from blank.
func notesWriteHandler(db Database, ns, seed string, c notesCopy, limit int) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		if ns == "" {
			return "", fmt.Errorf("there is no notes block to write here")
		}
		text := strings.TrimSpace(stringArg(args, "text"))
		section := strings.TrimSpace(stringArg(args, "section"))
		if section != "" {
			current := ResolveOperatingNotes(db, ns, seed).Text
			next, err := notes.ApplyNoteSection(current, section, text)
			if err != nil {
				return "", err
			}
			if err := c.copiesKV(ctx, ns, current, next); err != nil {
				return "", err
			}
			// Over the limit, the agent's section is kept as written and the
			// rest condensed to make room (fitNotesAround); a person writing
			// in the notes panel is refused instead, and so is a write the
			// condensing could not fit.
			condensed := ""
			kvStore := c.writesKV(section, text)
			if n := len([]rune(next)); n > limit && kvStore {
				// A list of ids growing past the limit is not condensed around:
				// that would shorten the playbook to make room for the key-value store.
				// Refused, the agent is told where such a list goes.
				Log("[notes] %s: %q is a list of ids over the limit; refused rather than condensing the rest", ns, section)
			} else if n > limit && !notesWrittenByPerson(ctx) {
				if fitted, said, err := fitNotesAround(ctx, next, section, text, limit); err == nil {
					next, condensed = fitted, said
				} else {
					Debug("[notes] %s: condensing the rest to fit %q did not work: %v", ns, section, err)
				}
			}
			if n := len([]rune(next)); n > limit {
				// Named, not truncated. The model has the block in front of it
				// and can compress the part that is actually costing; a silent
				// trim leaves it reading a sentence that stops.
				msg := fmt.Sprintf("NOT saved: that would put %s at %d characters, %s.", c.name, n, overLimitAdvice(n, limit))
				if advice := notes.OverCapAdvice(next); advice != "" {
					msg += " " + advice
				}
				if kvStore {
					msg += " " + fmt.Sprintf(c.kvStore, section)
				} else {
					msg += c.kvAdvice(next)
				}
				return "", fmt.Errorf("%s This block injects into every turn, so it must stay compact", msg)
			}
			if _, over := notes.SaveOperatingNotesWithin(db, ns, next, limit); over {
				return "", fmt.Errorf("over the %d character limit: trim and retry", limit)
			}
			if text == "" {
				return fmt.Sprintf("Removed the %q section from %s. The rest of the block is unchanged.", section, c.name), nil
			}
			if condensed != "" {
				Log("[notes] %s: %q saved, the rest condensed to fit: %s", ns, section, condensed)
				return fmt.Sprintf("Updated the %q section of %s (%d of %d characters used). It did not fit, so the rest of the block was condensed to make room: %s. The version before is kept in the notes history. Check the condensed sections and put back anything that matters.",
					section, c.name, len([]rune(next)), limit, condensed), nil
			}
			return fmt.Sprintf("Updated the %q section of %s (%d of %d characters used). The rest of the block is unchanged.",
				section, c.name, len([]rune(next)), limit), nil
		}
		if c.lists != nil {
			if err := c.copiesKV(ctx, ns, ResolveOperatingNotes(db, ns, seed).Text, text); err != nil {
				return "", err
			}
		}
		if n := len([]rune(text)); n > limit {
			return "", fmt.Errorf("NOT saved: %s would be %d characters, %s. To change one part only, pass section: the rest of the block is condensed to make room.%s This block injects into every turn, so it must stay compact", c.name, n, overLimitAdvice(n, limit), c.kvAdvice(text))
		}
		_, over := notes.SaveOperatingNotesWithin(db, ns, text, limit)
		if over {
			return "", fmt.Errorf("over the %d character limit: trim and retry", limit)
		}
		if text == "" {
			return fmt.Sprintf("Cleared %s.", c.name), nil
		}
		return fmt.Sprintf("Updated %s: %s.", c.name, c.lands), nil
	}
}

// updateNotesToolDef binds the always-in-prompt Working notes block. Unlike
// store_fact (append an atomic rule), this REPLACES the whole block: the agent
// keeps a compact, current running-state note.
func (t *chatTurn) updateNotesToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "update_notes",
			Description: fmt.Sprintf("REWRITE your always-in-prompt \"Working notes\" block: a compact scratchpad of the CURRENT state of your work (what you're mid-way through, the shape of the task, transient context). This REPLACES the whole block; it does NOT append. Re-state the complete current note each time, trimming what's now stale. Use it for running state that changes turn to turn (\"drafting section 3 of the guide\", \"user wants the terse version\", \"waiting on the export to finish\"). Do NOT use it for durable rules or preferences (those go in store_fact), and NOT to record a tool/API bug (that gets fixed in the tool, not remembered). NEVER park a tool call here to make later (\"pending task: some_tool with x=y\"): a note cannot call a tool, and the invocation outlives the tool, next session its schema may not be loaded, and a remembered call you have no way to make becomes an improvised workaround. Record the GOAL (\"user wants a news roundup\"), not the call.\n\nPass `section` to update ONE named part and leave the rest alone: your own register, named by you, created the first time you write it. Use it when only that part changed; rewrite the whole block (text alone) when the shape of the work changes. Keep the WHOLE block under %d characters; sections share that budget rather than adding to it, so if it won't fit, COMPRESS: the limit exists to force a summary, not a log. Pass empty text to clear the block, or empty text WITH a section to remove just that section.", OperatingNotesCap),
			Parameters:  notesToolParams(OperatingNotesCap),
			Required:    []string{"text"},
			Caps:        []Capability{CapWrite},
		},
		Handler: t.cleanRoomRefuses("not saved", "working notes carry over to later conversations",
			datedArg(t.datedText, "text", notesWriteHandler(t.memStore(), factsNamespace(t.agent.ID), t.agent.SeedNotes, agentNotesCopy, OperatingNotesCap))),
	}
}

// datedArg runs h with args[field] dated (relative_dates.go), or refuses the
// call when a phrase in it could mean two days.
// cleanRoomRefuses wraps a tool that would carry something into later
// conversations or out of earlier ones: in a clean room (incognito, Fresh)
// it answers with the refusal the model can read, and does not run.
func (t *chatTurn) cleanRoomRefuses(verb, because string, h func(context.Context, map[string]any) (string, error)) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		if t.cleanRoom() {
			return "", t.refuseDurableMemoryInCleanRoom(verb, because)
		}
		return h(ctx, args)
	}
}

func datedArg(dated func(string) (string, error), field string, h func(context.Context, map[string]any) (string, error)) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		if s, ok := args[field].(string); ok && strings.TrimSpace(s) != "" {
			out, err := dated(s)
			if err != nil {
				return "", err
			}
			args[field] = out
		}
		return h(ctx, args)
	}
}
