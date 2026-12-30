package orchestrate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// --- helpers ---------------------------------------------------------------

// toLLMMessages converts the on-disk ChatMessage slice to the LLM
// Message slice the Chat call expects. A turn kept as it was sent replays
// from that (replayHistory); any other message is rebuilt by
// rebuiltLLMMessages.
func toLLMMessages(msgs []ChatMessage) []Message {
	return replayHistory(msgs, rebuiltLLMMessages)
}

// rebuiltLLMMessages is one stored message rebuilt for the model from what
// the thread keeps: its words, and on a reply its tool calls and results.
func rebuiltLLMMessages(mi int, m ChatMessage) []Message {
	// Shared with the dispatch builder (llmHistoryContent): a named speaker's
	// user turn keeps their name, an automated report card keeps its origin
	// marker. Rendering history here on its own is what let a group room's
	// participants collapse into one anonymous "user" voice in web chat.
	base := Message{Role: m.Role, Content: llmHistoryContent(m)}
	// Preserve tool calls + results across turns. ChatMessage.ToolCalls
	// (set on the assistant turn that fired them) gets expanded into
	// the LLM-protocol shape: the assistant message carries ToolCalls,
	// followed by a synthetic user message carrying ToolResults.
	// Without this, the LLM only sees the bare text content from
	// prior turns and has to re-derive what actually happened —
	// which manifests as "looping on what we're even talking about"
	// and re-asking questions whose answers came from tool returns.
	if m.Role == "assistant" && hasModelCalls(m.ToolCalls) {
		calls := make([]ToolCall, 0, len(m.ToolCalls))
		results := make([]ToolResult, 0, len(m.ToolCalls))
		for ti, tc := range m.ToolCalls {
			// A framework record (a machine step) is shown, never
			// replayed: the model did not make that call.
			if tc.Framework {
				continue
			}
			// Stable per-(message, tool-index) IDs so the
			// assistant's ToolCall.ID matches the corresponding
			// ToolResult.ID within this conversion.
			id := fmt.Sprintf("hist-%d-%d", mi, ti)
			calls = append(calls, ToolCall{
				ID:   id,
				Name: tc.Name,
				Args: tc.Args,
			})
			content := tc.Result
			isErr := false
			if tc.Err != "" {
				content = "Error: " + tc.Err
				isErr = true
			}
			results = append(results, ToolResult{
				ID:      id,
				Content: content,
				IsError: isErr,
			})
		}
		// The stored text is the reply written AFTER these calls, so it
		// replays after their results. It used to ride the call message
		// as if it came first, which left the turn ending on the
		// results: to the model, a turn it had not answered yet. On
		// Gemini the next user message then merged into the results
		// block, and the model finished that message as its own ("for
		// music generation and saves the result to the workspace?").
		reply := base.Content
		base.Content = ""
		base.ToolCalls = calls
		out := []Message{base}
		out = append(out, Message{
			Role:        "user",
			ToolResults: results,
		})
		if strings.TrimSpace(reply) != "" {
			out = append(out, Message{Role: "assistant", Content: reply})
		}
		return out
	}
	return []Message{base}
}

// A turn is replayed to the model as it was sent, not rebuilt from what the
// thread keeps (docs/design/stable-prompt-prefix.md, step 1).
//
// The thread keeps a turn for the page: the person's words as typed, a reply,
// the tool calls with their results. Rebuilding the model's history from that
// loses what the model was actually sent: the date stamp and the turn's hints
// on the person's message, each round as its own message with the model's own
// call ids, the notes the loop added between rounds. So every turn's
// conversation stopped matching the last turn's at the last turn's own
// message, and a provider's cache read nothing past it: the first call of
// every turn wrote the whole conversation again (the prefix watch's "differs
// from the last turn's" lines). A local model's single restart point was never
// a prefix of the next turn either.
//
// The fix keeps the turn as sent on its reply (ChatMessage.Sent) and replays
// that in place of the turn. A turn without it (every turn before this, a
// path that does not record it, one whose record does not line up with the
// thread any more) is rebuilt as before.

// replayHistory renders stored messages for the model. A turn whose reply
// carries Sent is replayed from it: the person's message through the turn's
// last round as the model last saw them, then the reply's words. Every other
// message goes through render, the caller's own way of rebuilding one.
//
// A turn is the person's message (a user message that is not a note picked up
// mid-turn) and the replies and mid-turn notes after it, up to the next
// person's message. Only the first reply in it with Sent counts; whatever
// follows that reply in the turn renders as before.
func replayHistory(msgs []ChatMessage, render func(int, ChatMessage) []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		if r := sentReplyFor(msgs, i); r >= 0 {
			out = append(out, cloneSent(msgs[r].Sent)...)
			if reply := llmHistoryContent(msgs[r]); strings.TrimSpace(reply) != "" {
				out = append(out, Message{Role: "assistant", Content: reply})
			}
			i = r
			continue
		}
		out = append(out, render(i, msgs[i])...)
	}
	return out
}

// isPersonsMessage is a message that opens a turn: a user message that is not
// a note the loop picked up between rounds (those are inside the turn, and
// inside its Sent).
func isPersonsMessage(m ChatMessage) bool {
	return m.Role == "user" && m.NoteID == ""
}

// sentReplyFor is the index of the reply whose Sent replays the turn msgs[i]
// opens, or -1. msgs[i] must be the person's message, and the Sent must open
// with it, or the record is about some other message (the thread was trimmed
// or folded under it) and the turn is rebuilt.
func sentReplyFor(msgs []ChatMessage, i int) int {
	if !isPersonsMessage(msgs[i]) {
		return -1
	}
	for j := i + 1; j < len(msgs); j++ {
		m := msgs[j]
		if isPersonsMessage(m) {
			return -1
		}
		if m.Role == "assistant" && len(m.Sent) > 0 {
			if sentOpensWith(m.Sent, msgs[i]) {
				return j
			}
			return -1
		}
	}
	return -1
}

// sentOpensWith reports whether a turn as sent opens with the stored message:
// a user message holding its words. The words as sent carry more (the stamp
// in front, the turn's hints after), never less.
func sentOpensWith(sent []Message, m ChatMessage) bool {
	return len(sent) > 0 && sent[0].Role == "user" &&
		strings.Contains(sent[0].Content, llmHistoryContent(m))
}

// cloneSent copies a stored turn for one request. The loop edits its history
// in place (a stale result dropped, a failure streak collapsed), and those
// edits must not reach the copy the thread keeps.
func cloneSent(sent []Message) []Message {
	out := make([]Message, len(sent))
	for i, m := range sent {
		m.ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
		for k := range m.ToolCalls {
			if m.ToolCalls[k].Args != nil {
				args := make(map[string]any, len(m.ToolCalls[k].Args))
				for key, v := range m.ToolCalls[k].Args {
					args[key] = v
				}
				m.ToolCalls[k].Args = args
			}
		}
		m.ToolResults = append([]ToolResult(nil), m.ToolResults...)
		out[i] = m
	}
	return out
}

// thisTurn is the part of a loop's returned history this turn added: from
// the live message on, which the caller put at index at and whose words are
// asked. The loop hands back the whole conversation, and an earlier turn
// replayed as it ran carries its tool calls, so a trace read from all of it
// credited every one of them to this turn. Found again by its words when the
// loop folded the history ahead of it; nil when it is not there at all, as an
// empty trace is true where one of earlier turns is not.
func thisTurn(hist []Message, at int, asked string) []Message {
	if at >= 0 && at < len(hist) && hist[at].Role == "user" && strings.Contains(hist[at].Content, asked) {
		return hist[at:]
	}
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].Role == "user" && strings.Contains(hist[i].Content, asked) {
			return hist[i:]
		}
	}
	return nil
}

// sentTurn is the turn to keep on its reply: the loop's returned history from
// the person's message (at, in what the loop was handed) through the last
// round the model was sent. asked is that message's text as handed to the
// loop, which the loop stamps and adds to but never cuts, so a history whose
// message at that place does not hold it has been reshaped under the turn and
// nothing is kept.
//
// What the model answered last is not part of any request, so the history is
// cut after the last user-role message: the reply replays from the stored
// reply's words, as before.
//
// Kept as the thread can store it: no picture or video bytes (a turn with an
// upload writes again from that message once), no reasoning (no provider this
// replays to is sent it, and it is the bulk of a round), and arguments as plain
// JSON values, which the session's encoding can always hold.
func sentTurn(hist []Message, at int, asked string) []Message {
	if at < 0 || at >= len(hist) || hist[at].Role != "user" || !strings.Contains(hist[at].Content, asked) {
		return nil
	}
	turn := hist[at:]
	for len(turn) > 0 && turn[len(turn)-1].Role != "user" {
		turn = turn[:len(turn)-1]
	}
	out := make([]Message, 0, len(turn))
	for _, m := range turn {
		m.Images, m.Videos, m.Reasoning = nil, nil, ""
		if len(m.ToolCalls) > 0 {
			calls := make([]ToolCall, len(m.ToolCalls))
			for k, tc := range m.ToolCalls {
				args, ok := plainArgs(tc.Args)
				if !ok {
					return nil
				}
				tc.Args = args
				calls[k] = tc
			}
			m.ToolCalls = calls
		}
		m.ToolResults = append([]ToolResult(nil), m.ToolResults...)
		out = append(out, m)
	}
	return out
}

// plainArgs is a call's arguments as JSON values only (strings, numbers,
// booleans, lists and objects of them). A provider sends them as JSON anyway,
// so the request is the same; what changes is that a value of some other Go
// type cannot fail the session's save. False when they are not JSON at all,
// and then the turn is not kept: replayed without them it would not be the
// turn as sent.
func plainArgs(args map[string]any) (map[string]any, bool) {
	if args == nil {
		return nil, true
	}
	b, err := json.Marshal(args)
	if err != nil {
		return nil, false
	}
	var out map[string]any
	if json.Unmarshal(b, &out) != nil {
		return nil, false
	}
	return out, true
}

// hasModelCalls reports whether any of a message's tool records is a call the
// model made, as opposed to a Framework record shown beside them.
func hasModelCalls(calls []PersistedToolCall) bool {
	for _, c := range calls {
		if !c.Framework {
			return true
		}
	}
	return false
}

// parsePlanSteps coerces the orchestrator's plan_set "steps" arg into
// PlanStep records. Accepts multiple shapes (LLMs occasionally regress
// to older ones even after the schema upgrade):
//
//   - []any of map[string]any with title + optional intent + optional worker_brief
//   - []any of strings (legacy: title-only)
//
// Empty / whitespace titles are dropped silently. Length is clipped
// to maxSteps with a log when the orchestrator overshoots its budget.
// normalizeFormStep coerces one entry from the ask_user_form tool's
// `steps` array into the shape the client renderer expects:
// {question, options:[...], multi:bool, type, placeholder}. Defensive
// against the LLM varying types (string options vs []any, missing fields).
// A non-empty `type` marks the step as a typed entry FIELD (text / number /
// textarea / select / password); the renderer switches to an all-at-once
// form when any step carries one.
// normalizeFormStep renders one authored step into the wire shape the ask-card
// renderer reads. The second return is a warning for the turn diagnostics when
// something about the step had to be overridden — a step that quietly changes
// shape is the kind of thing nobody can attribute afterward.
func normalizeFormStep(m map[string]any) (map[string]any, string) {
	out := map[string]any{
		"question": strings.TrimSpace(stringArg(m, "question")),
	}
	opts := formStepOptions(m)
	if len(opts) > 0 {
		out["options"] = opts
	}
	if v, ok := m["multi"].(bool); ok && v {
		out["multi"] = true
	}
	// Entry-field metadata. Only accept known types so a stray value can't
	// produce a broken input; anything else falls back to a choice/open step.
	warn := ""
	switch t := strings.ToLower(strings.TrimSpace(stringArg(m, "type"))); t {
	case "select":
		// A dropdown with nothing in it is worse than no dropdown: the control
		// renders, shows its "— choose —" placeholder, and there is nothing to
		// pick, so the question cannot be answered at all. Reported as "it just
		// says choose answer with nothing to select".
		//
		// A text field is the safe degradation — the user can still reply — so
		// the type is dropped rather than the step. The single-question path
		// already reasons this way ("the card earns its place exactly when it
		// has choices to click"); this is the same rule for form steps.
		if len(opts) == 0 {
			warn = fmt.Sprintf("A form step asked for a dropdown but listed no options, so it rendered as a text field: %q", out["question"])
			break
		}
		out["type"] = t
	case "text", "number", "textarea", "password":
		out["type"] = t
	}
	if ph := strings.TrimSpace(stringArg(m, "placeholder")); ph != "" {
		out["placeholder"] = ph
	}
	return out, warn
}

// formStepOptionKeys are the names a model writes the choices under. "options"
// is the schema's; the rest are what it reaches for when it is pattern-matching
// against some other form shape it has seen.
//
// Reading the aliases rather than only the documented key is the same
// concession stringSliceFromArgs already makes for the option VALUES, and for
// the same reason: a set of choices that arrives under a near-miss key is not a
// question with no answers, and rendering it as one strands the turn.
var formStepOptionKeys = []string{"options", "choices", "opts", "values", "answers"}

func formStepOptions(m map[string]any) []string {
	for _, k := range formStepOptionKeys {
		if opts := stringSliceFromArgs(m, k); len(opts) > 0 {
			return opts
		}
	}
	return nil
}

// askQuestionArgs reads an ask_user call's question and its choices.
//
// The question is "question", or "questions", which smaller models type for
// it. Either may arrive as a LIST: the question first, its choices after it,
// as a list or a JSON-encoded one. Observed:
//
//	questions: "[\"Where is the pain?\", \"upper right\", \"lower left\"]"
//
// Read as a plain string, that list was the question's text, and the person
// got raw JSON with no buttons. Read as a list, its first item is the
// question and the rest are its choices, unless several of them are
// questions (end in "?"), when they are one question asked in several parts.
// Choices given as options win over the list's.
func askQuestionArgs(args map[string]any) (string, []string) {
	options := formStepOptions(args)
	for _, key := range []string{"question", "questions"} {
		raw, ok := args[key]
		if !ok || raw == nil {
			continue
		}
		items := askListItems(raw)
		if items == nil {
			if q := strings.TrimSpace(stringArg(args, key)); q != "" {
				return q, options
			}
			continue
		}
		asked := 0
		for _, it := range items {
			if strings.HasSuffix(it, "?") {
				asked++
			}
		}
		if asked > 1 || len(items) == 1 {
			return strings.Join(items, "\n"), options
		}
		if len(options) == 0 {
			options = items[1:]
		}
		return items[0], options
	}
	return "", options
}

// askFormSteps is ask_user_form's steps sent to ask_user: a question value
// that is a list of questions, each with its own choices
// ([{"question": "...", "options": [...]}, ...]), as a list or JSON-encoded.
// Read as one question it was shown to the person as raw JSON, with no card to
// answer it by. Nil when the value is anything else, a list of plain strings
// included (askQuestionArgs reads those).
func askFormSteps(args map[string]any) []map[string]any {
	for _, key := range []string{"question", "questions"} {
		raw := args[key]
		if s, ok := raw.(string); ok {
			list, ok := looseJSONList(s)
			if !ok {
				continue
			}
			raw = list
		}
		list, ok := raw.([]any)
		if !ok || len(list) == 0 {
			continue
		}
		var steps []map[string]any
		for _, it := range list {
			m, ok := it.(map[string]any)
			if !ok || strings.TrimSpace(stringArg(m, "question")) == "" {
				return nil
			}
			step, _ := normalizeFormStep(m)
			steps = append(steps, step)
		}
		return steps
	}
	return nil
}

// looseJSONList reads a string a model wrote as a JSON list, forgiving the
// slip models make most: a comma after the last item ("[\"a\", \"b\", ]").
// Strict JSON refuses that, and the reader fell back to splitting on commas,
// so the choices came out as ["a", "b" and a lone "]", quotes and brackets
// on the buttons. False when it is not a list even so.
func looseJSONList(s string) ([]any, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") {
		return nil, false
	}
	var list []any
	if json.Unmarshal([]byte(s), &list) == nil {
		return list, true
	}
	if json.Unmarshal([]byte(trailingCommaRE.ReplaceAllString(s, "$1")), &list) == nil {
		return list, true
	}
	return nil, false
}

// trailingCommaRE is a comma closing a list or an object.
var trailingCommaRE = regexp.MustCompile(`,\s*([\]}])`)

// askListItems is a question value that is a list, as one or JSON-encoded,
// with its blank items dropped. Nil when it is not a list.
func askListItems(raw any) []string {
	var list []any
	switch v := raw.(type) {
	case []any:
		list = v
	case []string:
		for _, s := range v {
			list = append(list, s)
		}
	case string:
		var ok bool
		if list, ok = looseJSONList(v); !ok {
			return nil
		}
	default:
		return nil
	}
	var out []string
	for _, it := range list {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// looksLikeVacuousPlan returns a non-empty reason string when the plan
// consists entirely of no-op / "just respond" steps. Returns "" when
// the plan looks like real decomposition. Matches case-insensitively
// against title+intent+worker_brief for known empty-step phrasings.
//
// Triggers seen in real traces:
//   - title: "Respond to user", intent: "respond directly", brief: "..."
//   - "Acknowledge the message", "Reply to the user", "Compose the answer"
//   - briefs that name respond_directly as the only tool to use
//
// We reject when EVERY step matches at least one of these patterns —
// a single ack step at the end of a real plan is fine.
//
// A step that names a tool other than respond_directly is work, whatever its
// wording, and the phrases are matched against the title and intent only: the
// worker brief is long free text that routinely ends "report it in your final
// response". Observed: Builder's one-step plan to probe an endpoint, tools
// ["workspace"], was refused as a no-op on a phrase in its brief. The brief
// still counts when it names respond_directly, the trigger seen in traces.
func looksLikeVacuousPlan(steps []PlanStep) string {
	if len(steps) == 0 {
		return ""
	}
	emptyPatterns := []string{
		"respond_directly",
		"respond to the user",
		"respond to user",
		"reply to the user",
		"reply to user",
		"compose the reply",
		"compose the response",
		"compose the answer",
		"acknowledge the message",
		"acknowledge the user",
		"answer directly",
		"just respond",
		"summarize and reply",
		"summarize and respond",
		"final reply",
		"final response",
	}
	matchesEmpty := func(s string) bool {
		low := strings.ToLower(s)
		for _, p := range emptyPatterns {
			if strings.Contains(low, p) {
				return true
			}
		}
		return false
	}
	for _, st := range steps {
		for _, tool := range st.Tools {
			if name := strings.TrimSpace(tool); name != "" && name != "respond_directly" {
				return ""
			}
		}
		if !matchesEmpty(st.Title+" || "+st.Intent) && !strings.Contains(strings.ToLower(st.WorkerBrief), "respond_directly") {
			return ""
		}
	}
	return "every step is a 'just respond' / no-op step"
}

// sanitizePlanText cleans a plan-step title/intent a model handed over
// JSON-ENCODED instead of as plain text — the "messed-up plan" symptom: literal
// \n / \t / \" escape sequences plus a stray closing quote+comma leaked from an
// adjacent JSON field (e.g. a malformed ask_user payload dropped into a step).
// The framework stores tool args verbatim, so it decodes them here at the parse
// boundary — the one place every plan-card surface (live + replayed) funnels
// through. Conservative: only unescapes when literal escapes are present, only
// strips the exact quote / quote-comma leak signature.
func sanitizePlanText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, `",`))
	s = strings.TrimSpace(strings.TrimSuffix(s, `"`))
	s = strings.TrimPrefix(s, `"`)
	if strings.Contains(s, `\n`) || strings.Contains(s, `\t`) || strings.Contains(s, `\"`) {
		s = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r", `\"`, `"`, `\\`, `\`).Replace(s)
	}
	return strings.TrimSpace(s)
}

func parsePlanSteps(raw any, maxSteps int) []PlanStep {
	var out []PlanStep
	add := func(title, intent, brief string, tools []string) {
		title = sanitizePlanText(title)
		if title == "" {
			return
		}
		out = append(out, PlanStep{
			ID:          len(out) + 1,
			Title:       title,
			Intent:      sanitizePlanText(intent),
			WorkerBrief: strings.TrimSpace(brief),
			Tools:       tools,
			Status:      StepPending,
		})
	}
	switch v := raw.(type) {
	case []any:
		for _, x := range v {
			switch s := x.(type) {
			case string:
				add(s, "", "", nil)
			case map[string]any:
				add(stringArg(s, "title"), stringArg(s, "intent"), stringArg(s, "worker_brief"), stringSliceFromArgs(s, "tools"))
			}
		}
	case []string:
		for _, s := range v {
			add(s, "", "", nil)
		}
	case []map[string]any:
		for _, m := range v {
			add(stringArg(m, "title"), stringArg(m, "intent"), stringArg(m, "worker_brief"), stringSliceFromArgs(m, "tools"))
		}
	}
	if len(out) > maxSteps {
		Log("[orchestrate.plan] LLM returned %d steps; clipping to MaxPlanSteps=%d",
			len(out), maxSteps)
		out = out[:maxSteps]
	}
	return out
}
